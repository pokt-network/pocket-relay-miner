package pebblestore

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// fakeTickers replaces the loops' tickers: it records the interval each loop
// asked for and hands it a channel the test ticks.
type fakeTickers struct {
	asked chan time.Duration
	ticks chan time.Time
}

func newFakeTickers(s *Store) *fakeTickers {
	f := &fakeTickers{asked: make(chan time.Duration, 2), ticks: make(chan time.Time)}
	s.maint.newTicker = func(d time.Duration) (<-chan time.Time, func()) {
		f.asked <- d
		return f.ticks, func() {}
	}
	return f
}

// receive waits for one value on ch, and fails the test instead of hanging
// when a loop never sends it.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never happened", what)
		var zero T
		return zero
	}
}

func openMaintained(t *testing.T, cfg Config) *Store {
	t.Helper()
	cfg.Path = t.TempDir()
	cfg.SyncInterval = time.Hour
	s, err := Open(zerolog.Nop(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func family(name string) (lower, upper []byte) {
	return []byte(name + "\x00"), []byte(name + "\x01")
}

// countingSweeper reports family f with keys deleted on every run.
func countingSweeper(f string, keys int, runs chan<- struct{}) SweepFunc {
	lower, upper := family(f)
	return func(time.Time, func(time.Duration)) ([]Swept, error) {
		if runs != nil {
			runs <- struct{}{}
		}
		return []Swept{{Family: f, Lower: lower, Upper: upper, Keys: keys}}, nil
	}
}

// Each loop asks for the interval the config set, and an absent one is the
// default.
func TestMaintenance_TheLoopsRunOnTheConfiguredIntervals(t *testing.T) {
	for _, tc := range []struct {
		name               string
		cfg                Config
		sweep, compaction  time.Duration
		compactionLoopRuns bool
	}{
		{
			name: "configured", cfg: Config{SweepInterval: 7 * time.Minute, CompactionInterval: 3 * time.Hour},
			sweep: 7 * time.Minute, compaction: 3 * time.Hour, compactionLoopRuns: true,
		},
		{name: "defaults", sweep: 30 * time.Minute, compaction: time.Hour, compactionLoopRuns: true},
		{
			name: "compaction off", cfg: Config{SweepInterval: 7 * time.Minute, ManualCompactionOff: true},
			sweep: 7 * time.Minute,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openMaintained(t, tc.cfg)
			tickers := newFakeTickers(s)
			s.StartMaintenance()

			asked := []time.Duration{receive(t, tickers.asked, "the first loop asking for a ticker")}
			if tc.compactionLoopRuns {
				asked = append(asked, receive(t, tickers.asked, "the second loop asking for a ticker"))
				require.ElementsMatch(t, []time.Duration{tc.sweep, tc.compaction}, asked)
			} else {
				require.Equal(t, []time.Duration{tc.sweep}, asked)
			}
			require.NoError(t, s.Close())
			require.Empty(t, tickers.asked, "the compaction loop ran with manual compaction off")
		})
	}
}

// A registered sweeper runs once at registration, so a process that restarts
// more often than the interval still sweeps, and then on every tick.
func TestMaintenance_ASweeperRunsWhenRegisteredAndOnEveryTick(t *testing.T) {
	s := openMaintained(t, Config{ManualCompactionOff: true})
	tickers := newFakeTickers(s)
	swept := make(chan struct{}, 4)
	s.maint.afterSweep = func() { swept <- struct{}{} }
	runs := make(chan struct{}, 4)
	s.AddSweeper("a", countingSweeper("fa", 0, runs))
	s.StartMaintenance()
	receive(t, tickers.asked, "the sweep loop asking for a ticker")

	receive(t, swept, "the sweep asked for by the registration")
	require.Len(t, runs, 1, "registration asked for a sweep")
	tickers.ticks <- time.Now()
	receive(t, swept, "the sweep of a tick")
	require.Len(t, runs, 2, "a tick ran the sweeper again")
	require.Equal(t, 2.0, testutil.ToFloat64(s.maint.sweeps.WithLabelValues("a", "ok")))
}

// Only the families a sweep deleted from are compacted, one compaction each,
// and nothing at all when nothing was swept.
func TestMaintenance_CompactsOnlyTheFamiliesTheSweepDeletedFrom(t *testing.T) {
	s := openMaintained(t, Config{})
	s.AddSweeper("deleted", countingSweeper("fdeleted", 3, nil))
	s.AddSweeper("idle", countingSweeper("fidle", 0, nil))
	compacted := func() float64 { return testutil.ToFloat64(s.maint.compactions.WithLabelValues("compacted")) }

	s.compactOnce()
	require.Zero(t, compacted(), "nothing swept, nothing compacted")

	s.sweepOnce()
	require.Equal(t, 3.0, testutil.ToFloat64(s.maint.sweptKeys.WithLabelValues("fdeleted")))
	s.compactOnce()
	require.Equal(t, 1.0, compacted(), "one compaction, for the one family the sweep deleted from")

	s.compactOnce()
	require.Equal(t, 1.0, compacted(), "a family is compacted once per sweep that deleted from it")

	runs := func(result string) float64 { return testutil.ToFloat64(s.maint.compactionRuns.WithLabelValues(result)) }
	require.Equal(t, []float64{2, 1}, []float64{runs("nothing_swept"), runs("compacted")},
		"every run counts once, by what it found")
}

// Under L0 pressure the compaction is skipped and the families wait for the
// next run, which compacts them once the pressure is gone.
func TestMaintenance_SkipsCompactionUnderL0PressureAndKeepsTheFamilies(t *testing.T) {
	s := openMaintained(t, Config{})
	s.AddSweeper("deleted", countingSweeper("fdeleted", 3, nil))
	s.AddSweeper("other", countingSweeper("fother", 1, nil))
	s.sweepOnce()

	sublevels := l0CompactionPressure
	s.maint.l0Sublevels = func() int { return sublevels }
	s.compactOnce()
	require.Equal(t, 2.0, testutil.ToFloat64(s.maint.compactions.WithLabelValues("skipped_l0")), "one skip per family")
	require.Equal(t, 1.0, testutil.ToFloat64(s.maint.compactionRuns.WithLabelValues("skipped_l0")), "one skipped run")
	require.Zero(t, testutil.ToFloat64(s.maint.compactions.WithLabelValues("compacted")))

	sublevels = l0CompactionPressure - 1
	s.compactOnce()
	require.Equal(t, 2.0, testutil.ToFloat64(s.maint.compactions.WithLabelValues("compacted")), "the kept families are compacted once L0 recovers")
}

// A write stall counts once and adds how long it lasted, read through the
// store's collector; an end with no stall begun adds nothing.
func TestStore_CountsWriteStallsAndTheirDuration(t *testing.T) {
	s := openMaintained(t, Config{})
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(s.Collector()))
	read := func(name string) float64 {
		families, err := reg.Gather()
		require.NoError(t, err)
		for _, f := range families {
			if f.GetName() == name {
				return f.GetMetric()[0].GetCounter().GetValue()
			}
		}
		t.Fatalf("%s not collected", name)
		return 0
	}

	begin := time.Unix(1000, 0)
	s.writeStallBegin(begin)
	s.writeStallEnd(begin.Add(1500 * time.Millisecond))
	s.writeStallEnd(begin.Add(time.Hour))
	require.Equal(t, 1.0, read("ha_standalone_store_write_stalls_total"))
	require.Equal(t, 1.5, read("ha_standalone_store_write_stall_seconds_total"))
}

// The disk of the keys the sweep deleted comes back once the compaction runs,
// measured as Pebble's own estimate of the family's sstable bytes. Controls:
// with no sweep nothing comes back, and a sweep alone deletes the keys but
// leaves their bytes on disk.
func TestMaintenance_TheDiskOfSweptKeysComesBackAfterTheCompaction(t *testing.T) {
	const keys, valueSize = 20000, 1 << 10
	lower, upper := family("fbig")
	open := func(t *testing.T) *Store {
		s := openMaintained(t, Config{})
		// Random values: Pebble compresses sstable blocks, and a value of
		// zeros would take almost no disk to begin with.
		random := rand.NewChaCha8([32]byte{1})
		value := make([]byte, valueSize)
		for start := 0; start < keys; start += 1000 {
			batch := s.db.NewBatch()
			for i := start; i < start+1000; i++ {
				_, _ = random.Read(value)
				require.NoError(t, batch.Set([]byte(fmt.Sprintf("fbig\x00%06d", i)), value, nil))
			}
			require.NoError(t, s.Commit(batch))
		}
		require.NoError(t, s.db.Flush())
		return s
	}
	usage := func(t *testing.T, s *Store) uint64 {
		u, err := s.db.EstimateDiskUsage(lower, upper)
		require.NoError(t, err)
		return u
	}
	// The sweeper deletes every key of the family but the first 100, a
	// chunk at a time, as the real ones do.
	sweeper := func(s *Store) SweepFunc {
		return func(time.Time, func(time.Duration)) ([]Swept, error) {
			deleted := 0
			for start := 100; start < keys; start += 1000 {
				batch := s.db.NewBatch()
				for i := start; i < min(start+1000, keys); i++ {
					require.NoError(t, batch.Delete([]byte(fmt.Sprintf("fbig\x00%06d", i)), nil))
					deleted++
				}
				require.NoError(t, s.Commit(batch))
			}
			return []Swept{{Family: "fbig", Lower: lower, Upper: upper, Keys: deleted}}, nil
		}
	}

	t.Run("sweep and compaction", func(t *testing.T) {
		s := open(t)
		before := usage(t, s)
		require.Greater(t, before, uint64(keys*valueSize/2), "premise: the values are in sstables")
		s.AddSweeper("big", sweeper(s))
		s.sweepOnce()
		require.Equal(t, float64(usage(t, s)), testutil.ToFloat64(s.maint.familyBytes.WithLabelValues("fbig")),
			"the gauge is the family's estimate after the sweep")
		s.compactOnce()
		after := usage(t, s)
		require.Less(t, after, before/10, "before %d, after %d", before, after)
		got, closer, err := s.db.Get([]byte("fbig\x00000050"))
		require.NoError(t, err, "a live key of the family survives the compaction")
		require.Len(t, got, valueSize)
		require.NoError(t, closer.Close())
	})
	t.Run("control: no sweep", func(t *testing.T) {
		s := open(t)
		before := usage(t, s)
		s.sweepOnce()
		s.compactOnce()
		require.GreaterOrEqual(t, usage(t, s), before, "nothing swept, nothing compacted, nothing back")
	})
	t.Run("control: sweep without compaction", func(t *testing.T) {
		s := open(t)
		before := usage(t, s)
		s.AddSweeper("big", sweeper(s))
		s.sweepOnce()
		require.NoError(t, s.db.Flush())
		_, _, err := s.db.Get([]byte("fbig\x00019999"))
		require.ErrorIs(t, err, pebble.ErrNotFound, "the keys are deleted")
		require.GreaterOrEqual(t, usage(t, s), before, "but their bytes stay until a compaction")
	})
}
