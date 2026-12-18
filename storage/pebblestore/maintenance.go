package pebblestore

import (
	"context"
	"sort"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/pokt-network/pocket-relay-miner/logging"
)

// DefaultSweepInterval is how often the sweepers delete expired keys when the
// config sets no interval. A session lasts tens of minutes, so expired data
// waits at most about one more session before it is deleted.
const DefaultSweepInterval = 30 * time.Minute

// DefaultCompactionInterval is how often the key spans the sweepers deleted
// from are compacted when the config sets no interval.
const DefaultCompactionInterval = time.Hour

// l0CompactionPressure is the number of L0 sublevels at which a manual
// compaction is skipped: Pebble's own L0 compaction threshold. Past it, the
// slot belongs to the compactions that keep writes from stalling.
const l0CompactionPressure = 4

// maxConcurrentCompactions lets a manual compaction run beside an automatic
// one. With Pebble's default of 1, a manual compaction holds the only slot and
// L0 can grow until every commit stalls, relay publishes included.
const maxConcurrentCompactions = 2

// Swept is one key family a sweeper deleted from: its span and how many keys
// it deleted there, a range deletion counting as one.
type Swept struct {
	// Family names the span in metrics; a fixed set per sweeper.
	Family string
	// Lower and Upper bound the family's keys, Upper excluded.
	Lower, Upper []byte
	// Keys is how many keys or ranges this run deleted.
	Keys int
}

// SweepFunc deletes the keys that expired at now and reports every family it
// owns, with what it deleted in each. held is called with how long each chunk
// held the sweeper's lock.
type SweepFunc func(now time.Time, held func(time.Duration)) ([]Swept, error)

type sweeper struct {
	name string
	fn   SweepFunc
}

// maintenance runs the sweepers every sweep interval and compacts, every
// compaction interval, the families they deleted from since the last one.
type maintenance struct {
	sweepInterval      time.Duration
	compactionInterval time.Duration
	compactionOff      bool

	// Store.maintMu guards sweepers, families and pending. The two loops and
	// AddSweeper are its only users; no relay path takes it.
	sweepers []sweeper
	families map[string]Swept
	pending  map[string]Swept
	// kick asks the sweep loop for a sweep now: AddSweeper sends it, so a
	// process that restarts more often than the sweep interval still sweeps.
	kick chan struct{}

	// newTicker is time.NewTicker's channel and stop; a test replaces it before
	// StartMaintenance.
	newTicker func(time.Duration) (<-chan time.Time, func())
	// afterSweep and afterCompaction, when not nil, run after every tick of
	// their loop. Tests only.
	afterSweep      func()
	afterCompaction func()
	// l0Sublevels, when not nil, replaces the L0 sublevel count the
	// compaction reads. Tests only.
	l0Sublevels func() int

	sweeps          *prometheus.CounterVec
	sweepSeconds    *prometheus.HistogramVec
	lockHold        *prometheus.HistogramVec
	sweptKeys       *prometheus.CounterVec
	familyBytes     *prometheus.GaugeVec
	compactions     *prometheus.CounterVec
	compactionRuns  *prometheus.CounterVec
	compactSeconds  prometheus.Histogram
	intervalSeconds *prometheus.GaugeVec
}

func newMaintenance(cfg Config) *maintenance {
	sweepInterval := cfg.SweepInterval
	if sweepInterval <= 0 {
		sweepInterval = DefaultSweepInterval
	}
	compactionInterval := cfg.CompactionInterval
	if compactionInterval <= 0 {
		compactionInterval = DefaultCompactionInterval
	}
	m := &maintenance{
		sweepInterval:      sweepInterval,
		compactionInterval: compactionInterval,
		compactionOff:      cfg.ManualCompactionOff,
		families:           map[string]Swept{},
		pending:            map[string]Swept{},
		kick:               make(chan struct{}, 1),
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		},
		sweeps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_sweeps_total",
			Help:      "Runs of each sweeper of expired keys in the embedded store, by result; one run per sweep interval",
		}, []string{"sweeper", "result"}),
		sweepSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_sweep_duration_seconds",
			Help:      "Duration of one run of a sweeper of expired keys, its unlocked scan included",
			Buckets:   []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60},
		}, []string{"sweeper"}),
		lockHold: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_sweep_lock_hold_seconds",
			Help:      "How long one chunk of a sweep held the sweeper's lock, which the miner's ingestion (miner) or the relay publish path (kv) also takes",
			Buckets:   []float64{0.0001, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1},
		}, []string{"sweeper"}),
		sweptKeys: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_swept_keys_total",
			Help:      "Expired keys the sweepers deleted from the embedded store, by key family; a range deletion counts as one",
		}, []string{"family"}),
		familyBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_family_disk_bytes",
			Help:      "Pebble's estimate of the sstable bytes holding each swept key family, read after every sweep; deleted keys leave it only once a compaction rewrites them",
		}, []string{"family"}),
		compactions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_manual_compactions_total",
			Help:      "Manual compactions of the key families the sweepers deleted from, one per family, by result: compacted, failed, or skipped_l0 while L0 was under pressure",
		}, []string{"result"}),
		compactionRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_compaction_runs_total",
			Help:      "Runs of the compaction loop, one per compaction interval, by result: compacted, nothing_swept, skipped_l0, or failed when every family's compaction failed",
		}, []string{"result"}),
		compactSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_manual_compaction_duration_seconds",
			Help:      "Duration of one manual compaction of one key family",
			Buckets:   []float64{0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30, 60, 300},
		}),
		intervalSeconds: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "ha",
			Subsystem: "standalone",
			Name:      "store_maintenance_interval_seconds",
			Help:      "The configured sweep and compaction intervals; the compaction one is 0 when manual compaction is off",
		}, []string{"loop"}),
	}
	m.intervalSeconds.WithLabelValues("sweep").Set(sweepInterval.Seconds())
	if m.compactionOff {
		m.intervalSeconds.WithLabelValues("compaction").Set(0)
	} else {
		m.intervalSeconds.WithLabelValues("compaction").Set(compactionInterval.Seconds())
	}
	return m
}

func (m *maintenance) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		m.sweeps, m.sweepSeconds, m.lockHold, m.sweptKeys, m.familyBytes,
		m.compactions, m.compactionRuns, m.compactSeconds, m.intervalSeconds,
	}
}

// AddSweeper registers fn under name, replacing a sweeper of the same name,
// and asks for a sweep as soon as the sweep loop runs: what expired while the
// process was down is deleted at start, not one interval later. Every sweep
// tick runs it after that.
func (s *Store) AddSweeper(name string, fn SweepFunc) {
	m := s.maint
	s.maintMu.Lock()
	replaced := false
	for i := range m.sweepers {
		if m.sweepers[i].name == name {
			m.sweepers[i].fn = fn
			replaced = true
		}
	}
	if !replaced {
		m.sweepers = append(m.sweepers, sweeper{name: name, fn: fn})
	}
	s.maintMu.Unlock()
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// StartMaintenance starts the sweep loop and, unless manual compaction is off,
// the compaction loop. Close stops them before it closes the database, waiting
// for a compaction in progress. Idempotent.
func (s *Store) StartMaintenance() {
	s.maintOnce.Do(func() {
		s.wg.Add(1)
		go logging.RecoverGoRoutine(s.logger, "pebblestore_sweep", func(context.Context) {
			defer s.wg.Done()
			s.loop(s.maint.sweepInterval, s.maint.kick, s.sweepOnce, s.maint.afterSweep)
		})(context.Background())
		if s.maint.compactionOff {
			return
		}
		s.wg.Add(1)
		go logging.RecoverGoRoutine(s.logger, "pebblestore_compaction", func(context.Context) {
			defer s.wg.Done()
			s.loop(s.maint.compactionInterval, nil, s.compactOnce, s.maint.afterCompaction)
		})(context.Background())
	})
}

// loop runs run on every tick of interval and on every kick (nil: none).
func (s *Store) loop(interval time.Duration, kick <-chan struct{}, run func(), after func()) {
	tick, stop := s.maint.newTicker(interval)
	defer stop()
	for {
		select {
		case <-s.stop:
			return
		case <-tick:
		case <-kick:
		}
		select {
		case <-s.stop:
			return
		default:
			run()
			if after != nil {
				after()
			}
		}
	}
}

// sweepOnce runs every sweeper, records what each deleted, and marks those
// families for the next compaction.
func (s *Store) sweepOnce() {
	m := s.maint
	s.maintMu.Lock()
	sweepers := append([]sweeper(nil), m.sweepers...)
	s.maintMu.Unlock()

	for _, sw := range sweepers {
		start := time.Now()
		held := m.lockHold.WithLabelValues(sw.name)
		swept, err := sw.fn(start, func(d time.Duration) { held.Observe(d.Seconds()) })
		m.sweepSeconds.WithLabelValues(sw.name).Observe(time.Since(start).Seconds())
		result := "ok"
		if err != nil {
			result = "failed"
			s.logger.Warn().Err(err).Str("sweeper", sw.name).Msg("sweeping expired keys failed; retried on the next sweep")
		}
		m.sweeps.WithLabelValues(sw.name, result).Inc()
		s.maintMu.Lock()
		for _, f := range swept {
			m.families[f.Family] = f
			if f.Keys > 0 {
				m.sweptKeys.WithLabelValues(f.Family).Add(float64(f.Keys))
				m.pending[f.Family] = f
			}
		}
		s.maintMu.Unlock()
	}

	s.maintMu.Lock()
	families := make([]Swept, 0, len(m.families))
	for _, f := range m.families {
		families = append(families, f)
	}
	s.maintMu.Unlock()
	for _, f := range families {
		bytes, err := s.db.EstimateDiskUsage(f.Lower, f.Upper)
		if err != nil {
			continue
		}
		m.familyBytes.WithLabelValues(f.Family).Set(float64(bytes))
	}
}

// compactOnce compacts, one family at a time, the families swept since the
// last run. Under L0 pressure it compacts nothing and keeps them for the next
// run; a family whose compaction fails is kept too.
func (s *Store) compactOnce() {
	m := s.maint
	s.maintMu.Lock()
	pending := m.pending
	m.pending = map[string]Swept{}
	s.maintMu.Unlock()
	if len(pending) == 0 {
		m.compactionRuns.WithLabelValues("nothing_swept").Inc()
		return
	}
	keep := func(f Swept) {
		s.maintMu.Lock()
		if _, ok := m.pending[f.Family]; !ok {
			m.pending[f.Family] = f
		}
		s.maintMu.Unlock()
	}

	sublevels := 0
	if m.l0Sublevels != nil {
		sublevels = m.l0Sublevels()
	} else {
		sublevels = int(s.db.Metrics().Levels[0].Sublevels)
	}
	if sublevels >= l0CompactionPressure {
		m.compactions.WithLabelValues("skipped_l0").Add(float64(len(pending)))
		m.compactionRuns.WithLabelValues("skipped_l0").Inc()
		for _, f := range pending {
			keep(f)
		}
		return
	}
	names := make([]string, 0, len(pending))
	for name := range pending {
		names = append(names, name)
	}
	sort.Strings(names)
	compacted := 0
	defer func() {
		if compacted > 0 {
			m.compactionRuns.WithLabelValues("compacted").Inc()
		} else {
			m.compactionRuns.WithLabelValues("failed").Inc()
		}
	}()
	for _, name := range names {
		f := pending[name]
		start := time.Now()
		err := s.db.Compact(f.Lower, f.Upper, false)
		m.compactSeconds.Observe(time.Since(start).Seconds())
		if err != nil {
			m.compactions.WithLabelValues("failed").Inc()
			s.logger.Warn().Err(err).Str("family", name).Msg("manual compaction failed; retried on the next compaction")
			keep(f)
			continue
		}
		m.compactions.WithLabelValues("compacted").Inc()
		compacted++
	}
}
