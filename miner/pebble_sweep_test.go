//go:build test

package miner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// seedExpiredMarks stores one mark for each of n sessions, all past their
// dedup TTL at now, and returns the session IDs. idLen pads the IDs.
func seedExpiredMarks(t *testing.T, h *pebbleCommitHarness, n, idLen int, now time.Time) []string {
	t.Helper()
	old := now.Add(-h.backend.dedupCf.ttl() - time.Minute)
	ids := make([]string, n)
	h.backend.mu.Lock()
	defer h.backend.mu.Unlock()
	batch := h.store.DB().NewBatch()
	for i := range ids {
		id := fmt.Sprintf("s-%04d", i)
		if len(id) < idLen {
			id += strings.Repeat("x", idLen-len(id))
		}
		ids[i] = id
		h.backend.dedup.markLocked(batch, id, []byte("h"), old)
	}
	require.NoError(t, h.store.Commit(batch))
	return ids
}

// The sweep releases the backend lock between chunks: the miner's ingestion,
// which takes the same lock per relay batch, waits for one chunk at most, not
// for the whole sweep.
func TestPebbleBackend_TheSweepReleasesTheLockBetweenChunks(t *testing.T) {
	h := newPebbleCommitHarness(t, "pokt1sweep")
	now := time.Now()
	ids := seedExpiredMarks(t, h, 2*sweepChunkKeys+500, 0, now)

	chunks := 0
	h.backend.beforeSweepChunk = func() {
		chunks++
		require.True(t, h.backend.mu.TryLock(), "the lock is held between two chunks of the sweep")
		h.backend.mu.Unlock()
	}
	swept, err := h.backend.Sweep(now, nil)
	require.NoError(t, err)

	require.Equal(t, 3, chunks, "%d candidates in chunks of %d", len(ids), sweepChunkKeys)
	require.Equal(t, len(ids), swept[1].Keys)
	for _, id := range []string{ids[0], ids[len(ids)-1]} {
		require.Zero(t, h.marked(id), "session %s", id)
	}
}

// A chunk is also cut by its batch's size: long keys make a chunk of fewer
// candidates, so no batch reaches Pebble's large-batch threshold, which forces
// a memtable rotation every relay publish would wait for.
func TestPebbleBackend_TheSweepCutsAChunkByItsBatchSize(t *testing.T) {
	h := newPebbleCommitHarness(t, "pokt1sweep")
	now := time.Now()
	// Each session's deletes carry its 4 KiB ID three times: about 12 KiB,
	// so 200 sessions are about 2.4 MiB, past the large-batch threshold.
	ids := seedExpiredMarks(t, h, 200, 4<<10, now)

	chunks := 0
	h.backend.beforeSweepChunk = func() { chunks++ }
	swept, err := h.backend.Sweep(now, nil)
	require.NoError(t, err)

	require.GreaterOrEqual(t, chunks, 200*12<<10/sweepChunkBytes, "the byte cap cut the chunks")
	require.Equal(t, len(ids), swept[1].Keys)
}

// The sweep finds expired keys without the lock and deletes them under it,
// re-reading each: a session, a dedup TTL or a tree record written again
// between the scan and the delete is kept, as Redis keeps a key whose TTL was
// renewed before it expired.
func TestPebbleBackend_TheSweepKeepsWhatWasWrittenAfterItsScan(t *testing.T) {
	h := newPebbleCommitHarness(t, "pokt1sweep")
	now := time.Now()
	ttl := sessionTTL(h.backend.config.SessionTTL)
	sessions := h.backend.sessionStore("pokt1sweep").(*pebbleSessionStore)
	smst := h.backend.smstStore("pokt1sweep").(*pebbleSMSTStore)
	old := now.Add(-ttl - time.Minute)

	h.backend.mu.Lock()
	for _, id := range []string{"revived", "expired"} {
		snap := &SessionSnapshot{SessionID: id, State: SessionStateActive, LastUpdatedAt: old}
		_, err := sessions.writeLocked(snap, snap)
		require.NoError(t, err)
	}
	batch := h.store.DB().NewBatch()
	for _, id := range []string{"marks-revived", "marks-expired"} {
		h.backend.dedup.markLocked(batch, id, []byte("h"), old)
	}
	for _, id := range []string{"tree-revived", "tree-expired"} {
		smst.writeRecord(batch, smstLiveRoot, id, []byte("r"), now.Add(-time.Minute))
	}
	require.NoError(t, h.store.Commit(batch))
	h.backend.mu.Unlock()

	revived := false
	h.backend.beforeSweepChunk = func() {
		if revived {
			return
		}
		revived = true
		h.backend.mu.Lock()
		defer h.backend.mu.Unlock()
		snap := &SessionSnapshot{SessionID: "revived", State: SessionStateActive, LastUpdatedAt: now}
		_, err := sessions.writeLocked(snap, snap)
		require.NoError(t, err)
		batch := h.store.DB().NewBatch()
		h.backend.dedup.markLocked(batch, "marks-revived", []byte("h2"), now)
		smst.writeRecord(batch, smstLiveRoot, "tree-revived", []byte("r2"), now.Add(time.Hour))
		require.NoError(t, h.store.Commit(batch))
	}
	swept, err := h.backend.Sweep(now, nil)
	require.NoError(t, err)

	require.Equal(t, int64(1), h.count([]byte(pebbleSessionPrefix+"pokt1sweep\x00revived")), "a session written after the scan was deleted")
	require.Zero(t, h.count([]byte(pebbleSessionPrefix+"pokt1sweep\x00expired")))
	require.Equal(t, int64(2), h.marked("marks-revived"), "marks whose TTL slid after the scan were deleted")
	require.Zero(t, h.marked("marks-expired"))
	require.Equal(t, int64(1), h.count(smst.recordKey(smstLiveRoot, "tree-revived")), "a record written after the scan was deleted")
	require.Zero(t, h.count(smst.recordKey(smstLiveRoot, "tree-expired")))
	require.Equal(t, 1, swept[0].Keys, "only the session still expired is counted")
	require.Equal(t, 1, swept[2].Keys, "only the record still expired is counted")
}

// The sweep reports its three families with spans that hold every key of each
// and no key of the families between them.
func TestPebbleBackend_TheSweepReportsItsFamiliesSpans(t *testing.T) {
	h := newPebbleCommitHarness(t, "pokt1sweep")
	swept, err := h.backend.Sweep(time.Now(), nil)
	require.NoError(t, err)

	inside := map[string][]string{
		familySessions: {pebbleSessionPrefix + "a\x00b"},
		familyDedup:    {pebbleDedupPrefix + "s\x00h", pebbleDedupTTLPrefix + "s"},
		familySMST:     {pebbleSMSTNodesPrefix + "a\x00s\x00f", pebbleSMSTRecordPrefix + "a\x00s\x000"},
	}
	// The relay queue and the rebroadcast families sort between them.
	outside := []string{"q\x00stream", "qlast\x00stream", "rb\x00x", "rbg\x00x", "kv\x00k"}
	require.Len(t, swept, 3)
	for _, f := range swept {
		for _, key := range inside[f.Family] {
			require.True(t, key >= string(f.Lower) && key < string(f.Upper), "%q outside %s", key, f.Family)
		}
		for _, key := range outside {
			require.False(t, key >= string(f.Lower) && key < string(f.Upper), "%q inside %s", key, f.Family)
		}
	}
}
