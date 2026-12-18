package miner

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"

	"github.com/cockroachdb/pebble"

	"github.com/pokt-network/pocket-relay-miner/storage/kv"
	"github.com/pokt-network/pocket-relay-miner/storage/pebblestore"
)

// A sweep deletes at most sweepChunkKeys candidates, or sweepChunkBytes of
// batch, per hold of b.mu: the miner's ingestion waits for at most one chunk,
// and the batch stays far below Pebble's large-batch threshold (half its 4 MiB
// memtable), past which a commit forces a memtable rotation that every other
// commit, relay publishes included, waits for.
const (
	sweepChunkKeys  = 1000
	sweepChunkBytes = 256 << 10
)

// Families the sweep reports to the store, each a contiguous key span:
// sessions; dedup marks with their TTLs (mdedup\x00 sorts right before
// mdedupx\x00); session-tree nodes with their records (smstn\x00 right before
// smstr\x00).
const (
	familySessions = "miner_sessions"
	familyDedup    = "miner_dedup"
	familySMST     = "miner_smst"
)

// Sweep deletes what Redis TTLs would have expired and no supplier's scan
// reaches: the sessions of every supplier, including one no longer served,
// the dedup marks of every session, including one with no snapshot, and the
// session trees' expired records and nodes. It finds them without b.mu and
// deletes them in chunks under it, re-reading each key first: one written
// again since the scan is kept. Its signature is pebblestore.SweepFunc; the
// store's sweep loop runs it every sweep interval.
func (b *PebbleStoreBackend) Sweep(now time.Time, held func(time.Duration)) ([]pebblestore.Swept, error) {
	ttl := sessionTTL(b.config.SessionTTL)
	var errs []error

	sessions, err := b.expiredSessions(now, ttl)
	errs = append(errs, err)
	nSessions, err := b.deleteInChunks(len(sessions), held, func(batch *pebble.Batch, i int) (bool, error) {
		raw, ok, err := b.get(sessions[i])
		if err != nil || !ok {
			return false, err
		}
		snap := &SessionSnapshot{}
		if json.Unmarshal(raw, snap) != nil || !sessionExpired(snap, ttl, now) {
			return false, nil
		}
		_ = batch.Delete(sessions[i], nil)
		b.dedup.deleteSessionLocked(batch, snap.SessionID)
		return true, nil
	})
	errs = append(errs, err)

	records, err := b.expiredSMSTRecords(now)
	errs = append(errs, err)
	nRecords, err := b.deleteInChunks(len(records), held, func(batch *pebble.Batch, i int) (bool, error) {
		key := records[i]
		raw, ok, err := b.get(key)
		if err != nil || !ok {
			return false, err
		}
		if _, _, expired, decErr := kv.DecodeValue(raw, now); decErr != nil || !expired {
			return false, nil
		}
		_ = batch.Delete(key, nil)
		if key[len(key)-1] == byte('0'+smstNodes) {
			// key is smstr\x00<supplier>\x00<session>\x00<record>.
			session := key[len(pebbleSMSTRecordPrefix) : len(key)-1]
			nodes := append([]byte(pebbleSMSTNodesPrefix), session...)
			_ = batch.DeleteRange(nodes, keyUpperBound(nodes), nil)
		}
		return true, nil
	})
	errs = append(errs, err)

	ttls, err := b.expiredDedupTTLs(now)
	errs = append(errs, err)
	nDedup, err := b.deleteInChunks(len(ttls), held, func(batch *pebble.Batch, i int) (bool, error) {
		value, ok, err := b.get(dedupTTLKey(ttls[i]))
		if err != nil || !ok {
			return false, err
		}
		if len(value) == 8 && int64(binary.BigEndian.Uint64(value)) > now.UnixMilli() {
			return false, nil
		}
		b.dedup.deleteSessionLocked(batch, ttls[i])
		return true, nil
	})
	errs = append(errs, err)

	sessionSpan := []byte(pebbleSessionPrefix)
	dedupSpan := []byte(pebbleDedupPrefix)
	smstSpan := []byte(pebbleSMSTNodesPrefix)
	return []pebblestore.Swept{
		{Family: familySessions, Lower: sessionSpan, Upper: keyUpperBound(sessionSpan), Keys: nSessions},
		// A deleted session's marks go with it.
		{Family: familyDedup, Lower: dedupSpan, Upper: keyUpperBound([]byte(pebbleDedupTTLPrefix)), Keys: nSessions + nDedup},
		{Family: familySMST, Lower: smstSpan, Upper: keyUpperBound([]byte(pebbleSMSTRecordPrefix)), Keys: nRecords},
	}, errors.Join(errs...)
}

// sessionExpired reports a session nothing has written to for ttl.
func sessionExpired(snap *SessionSnapshot, ttl time.Duration, now time.Time) bool {
	return !snap.LastUpdatedAt.IsZero() && snap.LastUpdatedAt.Add(ttl).Before(now)
}

// deleteInChunks offers the candidates 0..n-1 to del, a chunk at a time under
// b.mu, and commits each chunk's batch. del re-reads candidate i, adds its
// deletes to batch and reports whether it deleted anything. It returns how
// many candidates were deleted.
func (b *PebbleStoreBackend) deleteInChunks(n int, held func(time.Duration), del func(batch *pebble.Batch, i int) (bool, error)) (int, error) {
	deleted := 0
	for i := 0; i < n; {
		if b.beforeSweepChunk != nil {
			b.beforeSweepChunk()
		}
		b.mu.Lock()
		start := time.Now()
		batch := b.store.DB().NewBatch()
		offered, found := 0, 0
		var err error
		for ; i < n && offered < sweepChunkKeys && batch.Len() < sweepChunkBytes; i++ {
			var ok bool
			ok, err = del(batch, i)
			if err != nil {
				break
			}
			offered++
			if ok {
				found++
			}
		}
		if err == nil && found > 0 {
			err = b.store.Commit(batch)
		} else {
			_ = batch.Close()
		}
		b.mu.Unlock()
		if held != nil {
			held(time.Since(start))
		}
		if err != nil {
			return deleted, err
		}
		deleted += found
	}
	return deleted, nil
}

// expiredSessions lists the keys of every supplier's sessions expired at now.
// Called without b.mu.
func (b *PebbleStoreBackend) expiredSessions(now time.Time, ttl time.Duration) ([][]byte, error) {
	prefix := []byte(pebbleSessionPrefix)
	iter, err := b.store.DB().NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: keyUpperBound(prefix)})
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for valid := iter.First(); valid; valid = iter.Next() {
		snap := &SessionSnapshot{}
		if json.Unmarshal(iter.Value(), snap) != nil || !sessionExpired(snap, ttl, now) {
			continue
		}
		out = append(out, append([]byte(nil), iter.Key()...))
	}
	return out, errors.Join(iter.Error(), iter.Close())
}

// expiredSMSTRecords lists the session-tree records past their expiry at now.
// Called without b.mu.
func (b *PebbleStoreBackend) expiredSMSTRecords(now time.Time) ([][]byte, error) {
	prefix := []byte(pebbleSMSTRecordPrefix)
	iter, err := b.store.DB().NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: keyUpperBound(prefix)})
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for valid := iter.First(); valid; valid = iter.Next() {
		if _, _, expired, decErr := kv.DecodeValue(iter.Value(), now); decErr != nil || !expired {
			continue
		}
		out = append(out, append([]byte(nil), iter.Key()...))
	}
	return out, errors.Join(iter.Error(), iter.Close())
}

// expiredDedupTTLs lists the sessions whose dedup marks' TTL ran out at now,
// or whose TTL record is malformed. Called without b.mu.
func (b *PebbleStoreBackend) expiredDedupTTLs(now time.Time) ([]string, error) {
	prefix := []byte(pebbleDedupTTLPrefix)
	iter, err := b.store.DB().NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: keyUpperBound(prefix)})
	if err != nil {
		return nil, err
	}
	var out []string
	for valid := iter.First(); valid; valid = iter.Next() {
		if v := iter.Value(); len(v) == 8 && int64(binary.BigEndian.Uint64(v)) > now.UnixMilli() {
			continue
		}
		out = append(out, string(iter.Key()[len(prefix):]))
	}
	return out, errors.Join(iter.Error(), iter.Close())
}
