package detect

import (
	"fmt"
	"math"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

// DetectorState is the serialisable state of one detector. Exactly the
// field for its kind is set. It is encoded with encoding/gob.
type DetectorState struct {
	Name    string
	EWMA    *EWMAState
	Robust  []float64 // window in arrival order
	RobustN int
	Profile *ProfileState
	CUSUM   *CUSUMState
	Run     int // baseline-protection run length
}

// MetricSnapshot is everything a shard knows about one metric, minus the
// buckets still open (they are rebuilt from new points after a restart).
type MetricSnapshot struct {
	Agg       window.AggKind
	NextClose int64 // detectors have seen every bucket before this
	Detectors []DetectorState
	BaseSegs  map[string]window.Stat
	BaseN     int
}

// Export captures the state of every metric on this shard.
func (p *Processor) Export() map[string]MetricSnapshot {
	out := make(map[string]MetricSnapshot, len(p.metrics))
	for name, m := range p.metrics {
		ms := MetricSnapshot{Agg: m.agg, NextClose: m.bucketer.NextClose(), BaseN: m.base.N, BaseSegs: make(map[string]window.Stat, len(m.base.Segs))}
		for k, v := range m.base.Segs {
			ms.BaseSegs[k] = v
		}
		for _, d := range m.ens.dets {
			ms.Detectors = append(ms.Detectors, exportDetector(d))
		}
		out[name] = ms
	}
	return out
}

func exportDetector(d Detector) DetectorState {
	st := DetectorState{Name: d.Name()}
	switch v := d.(type) {
	case *EWMA:
		s := v.State
		st.EWMA = &s
	case *RobustZ:
		st.Robust, st.RobustN = v.win.Ordered(nil), v.n
	case *Seasonal:
		v.prof.Snapshot()
		s := v.prof.State
		s.Trend = append([]float64(nil), s.Trend...)
		st.Profile, st.Run = &s, v.g.Run
	case *CUSUM:
		v.prof.Snapshot()
		s := v.prof.State
		s.Trend = append([]float64(nil), s.Trend...)
		c := v.State
		st.Profile, st.CUSUM, st.Run = &s, &c, v.g.Run
	}
	return st
}

// Import restores metric states produced by Export. Detectors are matched
// by name, so a metric whose detector list changed keeps the state of the
// detectors it still has and warms up the new ones.
func (p *Processor) Import(states map[string]MetricSnapshot) error {
	for name, ms := range states {
		m := p.state(name)
		if m == nil {
			return fmt.Errorf("import %s: too many metrics", name)
		}
		m.bucketer.SetNextClose(ms.NextClose)
		m.base.N = ms.BaseN
		for k, v := range ms.BaseSegs {
			m.base.Segs[k] = v
		}
		byName := map[string]DetectorState{}
		for _, d := range ms.Detectors {
			byName[d.Name] = d
		}
		for _, d := range m.ens.dets {
			if st, ok := byName[d.Name()]; ok {
				importDetector(d, st)
			}
		}
	}
	return nil
}

func importDetector(d Detector, st DetectorState) {
	switch v := d.(type) {
	case *EWMA:
		if st.EWMA != nil {
			v.State = *st.EWMA
		}
	case *RobustZ:
		for _, x := range st.Robust {
			v.win.Add(x)
		}
		v.n = st.RobustN
	case *Seasonal:
		if st.Profile != nil {
			v.prof.State = *st.Profile
			v.prof.Restore()
			v.g.Run = st.Run
		}
	case *CUSUM:
		if st.Profile != nil {
			v.prof.State = *st.Profile
			v.prof.Restore()
			v.g.Run = st.Run
		}
		if st.CUSUM != nil {
			v.State = *st.CUSUM
		}
	}
}

// Replay feeds a bucket recovered from the write-ahead log to the metric's
// detectors, so baselines catch up with buckets closed after the last
// snapshot. Buckets the detectors have already seen (before NextClose) and
// empty (NaN) values are ignored. It reports whether the value was applied.
// Segment baselines are not in the log; they relearn within a few buckets.
func (p *Processor) Replay(metric string, ts time.Time, value float64) bool {
	m := p.state(metric)
	if m == nil || ts.UnixNano() < m.bucketer.NextClose() || math.IsNaN(value) {
		return false
	}
	m.ens.Update(model.Point{Metric: metric, TS: ts, Value: value})
	m.bucketer.SetNextClose(ts.UnixNano() + int64(p.step))
	return true
}
