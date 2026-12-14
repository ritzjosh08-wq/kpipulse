package eval

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Scoring parameters. A window is detected by an alarm between its start
// and its end, or within Grace of its start when it is shorter than that
// (a one-minute spike is seen when its bucket closes). Alarms up to Grace
// after a window ends are not false alarms: the end of a level shift or
// drift is itself a change, but it does not count as detecting it. MergeGap joins alarms separated by at
// most this many quiet buckets into one predicted event, matching how the
// alert manager keeps an incident open.
const (
	Grace    = 15 * time.Minute
	MergeGap = 5
)

// Ensemble is the name of the combined detector in results.
const Ensemble = "ensemble"

// tally holds the raw counts for one detector; results add tallies across
// seeds and metrics before computing rates.
type tally struct {
	Windows, Detected int
	PredEvents        int // predicted events, gap alarms excluded
	FalseEvents       int
	GapAlarms         int
	FalseByDay        map[string]int // false events by day kind
	CleanBuckets      int
	FalseBuckets      int
	PointTP, PointFP  int
	PointFN           int
	Delays            []float64 // minutes, detected windows
	ByType            map[string]*typeTally
}

type typeTally struct {
	Windows, Detected int
	Delays            []float64
}

func newTally() *tally {
	return &tally{FalseByDay: map[string]int{}, ByType: map[string]*typeTally{}}
}

func (t *tally) add(o *tally) {
	t.Windows += o.Windows
	t.Detected += o.Detected
	t.PredEvents += o.PredEvents
	t.FalseEvents += o.FalseEvents
	t.GapAlarms += o.GapAlarms
	t.CleanBuckets += o.CleanBuckets
	t.FalseBuckets += o.FalseBuckets
	t.PointTP += o.PointTP
	t.PointFP += o.PointFP
	t.PointFN += o.PointFN
	t.Delays = append(t.Delays, o.Delays...)
	for k, v := range o.FalseByDay {
		t.FalseByDay[k] += v
	}
	for k, v := range o.ByType {
		tt := t.ByType[k]
		if tt == nil {
			tt = &typeTally{}
			t.ByType[k] = tt
		}
		tt.Windows += v.Windows
		tt.Detected += v.Detected
		tt.Delays = append(tt.Delays, v.Delays...)
	}
}

type span struct {
	start, end time.Time // end exclusive
	ev         *Event
}

func (s span) has(t time.Time) bool { return !t.Before(s.start) && t.Before(s.end) }

// scoreSeries scores one metric of one seed for one detector. fired says
// whether a bucket was flagged.
func scoreSeries(seed SeedInfo, s []Bucket, fired func(Bucket) bool, step time.Duration) *tally {
	t := newTally()
	var wins, gaps []span
	for i := range seed.Events {
		e := &seed.Events[i]
		switch {
		case e.IsAnomaly:
			wins = append(wins, span{e.Start, e.End.Add(Grace), e})
		case e.Type == CondGap:
			gaps = append(gaps, span{e.Start, e.End.Add(Grace), e})
		}
	}
	in := func(sp []span, ts time.Time) bool {
		for _, w := range sp {
			if w.has(ts) {
				return true
			}
		}
		return false
	}
	labelled := func(ts time.Time) bool {
		for _, w := range wins {
			if !ts.Before(w.ev.Start) && ts.Before(w.ev.End) {
				return true
			}
		}
		return false
	}

	// windows: detected and delay
	first := make([]time.Time, len(wins))
	var flagged []time.Time
	for _, b := range s {
		if b.TS.Before(seed.ScoredFrom) || !b.TS.Before(seed.End) {
			continue
		}
		f := fired(b)
		if f {
			flagged = append(flagged, b.TS)
			for i, w := range wins {
				// detection must come during the window (or within Grace of
				// its start for windows shorter than that): an alarm when a
				// level shift reverts hours later is not a detection,
				// although it is not a false alarm either
				until := w.ev.End
				if s := w.ev.Start.Add(Grace); s.After(until) {
					until = s
				}
				if !b.TS.Before(w.ev.Start) && b.TS.Before(until) && first[i].IsZero() {
					first[i] = b.TS
				}
			}
		}
		// point level and clean-bucket false alarms
		switch lab := labelled(b.TS); {
		case lab && f:
			t.PointTP++
		case lab:
			t.PointFN++
		case in(wins, b.TS) || in(gaps, b.TS):
			// grace after a window, or a gap: neither normal nor anomalous
		default:
			t.CleanBuckets++
			if f {
				t.FalseBuckets++
				t.PointFP++
			}
		}
	}
	for i, w := range wins {
		tt := t.ByType[w.ev.Type]
		if tt == nil {
			tt = &typeTally{}
			t.ByType[w.ev.Type] = tt
		}
		t.Windows++
		tt.Windows++
		if !first[i].IsZero() {
			d := first[i].Add(step).Sub(w.ev.Start).Minutes()
			t.Detected++
			tt.Detected++
			t.Delays = append(t.Delays, d)
			tt.Delays = append(tt.Delays, d)
		}
	}

	// predicted events
	for i := 0; i < len(flagged); {
		j := i
		for j+1 < len(flagged) && flagged[j+1].Sub(flagged[j]) <= time.Duration(MergeGap+1)*step {
			j++
		}
		ev := span{flagged[i], flagged[j].Add(step), nil}
		overlaps := func(sp []span) bool {
			for _, w := range sp {
				if ev.start.Before(w.end) && w.start.Before(ev.end) {
					return true
				}
			}
			return false
		}
		switch {
		case overlaps(wins):
			t.PredEvents++
		case overlaps(gaps):
			t.GapAlarms++
		default:
			t.PredEvents++
			t.FalseEvents++
			t.FalseByDay[seed.DayKind]++
		}
		i = j + 1
	}
	return t
}

// PRF is precision, recall and F1.
type PRF struct {
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	F1        float64 `json:"f1"`
}

func prf(tp, fp, fn float64) PRF {
	var r PRF
	if tp+fp > 0 {
		r.Precision = tp / (tp + fp)
	}
	if tp+fn > 0 {
		r.Recall = tp / (tp + fn)
	}
	if r.Precision+r.Recall > 0 {
		r.F1 = 2 * r.Precision * r.Recall / (r.Precision + r.Recall)
	}
	return r.round()
}

func (p PRF) round() PRF {
	return PRF{round3(p.Precision), round3(p.Recall), round3(p.F1)}
}

func round3(x float64) float64 { return math.Round(x*1000) / 1000 }

// TypeResult is one anomaly type's share of a detector's result.
type TypeResult struct {
	Windows  int `json:"windows"`
	Detected int `json:"detected"`
	PRF
	DelayMedian float64 `json:"delay_median_min"`
	DelayP90    float64 `json:"delay_p90_min"`
}

// DetectorResult is the score of one detector (or the ensemble).
type DetectorResult struct {
	Name         string                `json:"name"`
	Event        PRF                   `json:"event"`
	Point        PRF                   `json:"point"`
	Windows      int                   `json:"windows"`
	Detected     int                   `json:"detected"`
	FalseEvents  int                   `json:"false_events"`
	FalseByDay   map[string]int        `json:"false_events_by_day"`
	GapAlarms    int                   `json:"gap_alarms"`
	FPPer10k     float64               `json:"fp_per_10k_clean"`
	CleanBuckets int                   `json:"clean_buckets"`
	DelayMedian  float64               `json:"delay_median_min"`
	DelayP90     float64               `json:"delay_p90_min"`
	ByType       map[string]TypeResult `json:"by_type"`
}

func (t *tally) result(name string) DetectorResult {
	r := DetectorResult{Name: name, Windows: t.Windows, Detected: t.Detected, FalseEvents: t.FalseEvents, FalseByDay: t.FalseByDay,
		GapAlarms: t.GapAlarms, CleanBuckets: t.CleanBuckets, ByType: map[string]TypeResult{}}
	// event precision counts predicted events; recall counts windows
	tpEvents := float64(t.PredEvents - t.FalseEvents)
	r.Event = prf(tpEvents, float64(t.FalseEvents), 0)
	r.Event.Recall = 0
	if t.Windows > 0 {
		r.Event.Recall = float64(t.Detected) / float64(t.Windows)
	}
	r.Event = f1(r.Event)
	r.Point = prf(float64(t.PointTP), float64(t.PointFP), float64(t.PointFN))
	if t.CleanBuckets > 0 {
		r.FPPer10k = math.Round(float64(t.FalseBuckets)/float64(t.CleanBuckets)*1e4*10) / 10
	}
	r.DelayMedian, r.DelayP90 = quantile(t.Delays, 0.5), quantile(t.Delays, 0.9)
	for typ, tt := range t.ByType {
		tr := TypeResult{Windows: tt.Windows, Detected: tt.Detected, DelayMedian: quantile(tt.Delays, 0.5), DelayP90: quantile(tt.Delays, 0.9)}
		// false alarms have no type: each type is charged its share of
		// them, in proportion to its windows
		fp := 0.0
		if t.Windows > 0 {
			fp = float64(t.FalseEvents) * float64(tt.Windows) / float64(t.Windows)
		}
		tr.PRF = prf(float64(tt.Detected), fp, float64(tt.Windows-tt.Detected))
		r.ByType[typ] = tr
	}
	return r
}

func f1(p PRF) PRF {
	p.F1 = 0
	if p.Precision+p.Recall > 0 {
		p.F1 = 2 * p.Precision * p.Recall / (p.Precision + p.Recall)
	}
	return p.round()
}

// quantile by linear interpolation; 0 for no data.
func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	pos := q * float64(len(s)-1)
	lo := int(math.Floor(pos))
	hi := min(lo+1, len(s)-1)
	v := s[lo] + (s[hi]-s[lo])*(pos-float64(lo))
	return math.Round(v*10) / 10
}

// RootCauseResult scores the root-cause engine on localized anomalies.
type RootCauseResult struct {
	Localized int     `json:"localized"` // localized anomalies
	Explained int     `json:"explained"` // of those, with an incident and a report
	Top1      int     `json:"top1"`
	Top3      int     `json:"top3"`
	Partial   int     `json:"partial"` // top-1 is the true segment's parent or child
	Top1Rate  float64 `json:"top1_rate"`
	Top3Rate  float64 `json:"top3_rate"`
	// rates are over explained anomalies: a missed anomaly has no report
	ByDepth map[int][2]int `json:"by_depth"` // depth -> {explained, top1}
}

// Candidates ranks a report's segments the way the UI presents them: the
// drill-down path, then the sub-segments listed under its first level,
// then each dimension's leading segment, then the rest.
func Candidates(rc *model.RootCauseReport, k int) []string {
	if rc == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(path []model.Dimension) {
		key := pathKey(path)
		if key != "" && !seen[key] && len(out) < k {
			seen[key] = true
			out = append(out, key)
		}
	}
	add(rc.TopPath)
	if len(rc.TopPath) > 0 {
		head := pathKey(rc.TopPath[:1])
		for _, d := range rc.Dimensions {
			for _, s := range d.Segments {
				if pathKey(s.Path) == head {
					for _, c := range s.Children {
						add(c.Path)
					}
				}
			}
		}
	}
	for _, d := range rc.Dimensions {
		if len(d.Segments) > 0 {
			add(d.Segments[0].Path)
		}
	}
	var walk func([]model.Segment)
	walk = func(segs []model.Segment) {
		for _, s := range segs {
			add(s.Path)
			walk(s.Children)
		}
	}
	for _, d := range rc.Dimensions {
		walk(d.Segments)
	}
	return out
}

// pathKey renders a path as sorted lower-case "k=v" joined by "/", so the
// order of drill-down does not matter.
func pathKey(path []model.Dimension) string {
	parts := make([]string, len(path))
	for i, d := range path {
		parts[i] = strings.ToLower(d.Name + "=" + d.Value)
	}
	return normKey(parts)
}

// rootKey normalises a dataset root_segment the same way.
func rootKey(root string) string {
	if root == "" {
		return ""
	}
	return normKey(strings.Split(strings.ToLower(root), "/"))
}

// normKey sorts the parts and drops the channel when a device is named:
// in these datasets every device belongs to one channel, so
// "region=eu/device=ios" and "region=eu/channel=mobile/device=ios" are the
// same segment.
func normKey(parts []string) string {
	hasDevice := false
	for _, p := range parts {
		hasDevice = hasDevice || strings.HasPrefix(p, "device=")
	}
	out := parts[:0:0]
	for _, p := range parts {
		if hasDevice && strings.HasPrefix(p, "channel=") {
			continue
		}
		out = append(out, p)
	}
	sort.Strings(out)
	return strings.Join(out, "/")
}

// related reports whether one key's dimensions are a proper subset of the
// other's (a parent or child segment).
func related(a, b string) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	sa, sb := strings.Split(a, "/"), strings.Split(b, "/")
	if len(sa) > len(sb) {
		sa, sb = sb, sa
	}
	set := map[string]bool{}
	for _, x := range sb {
		set[x] = true
	}
	for _, x := range sa {
		if !set[x] {
			return false
		}
	}
	return true
}

// incidentFor returns the earliest incident whose anomalous buckets
// overlap the event's window (with grace), or nil.
func incidentFor(e Event, incidents []model.Incident) *model.Incident {
	var best *model.Incident
	for i := range incidents {
		in := &incidents[i]
		if in.Start.Before(e.End.Add(Grace)) && !in.End.Before(e.Start) {
			if best == nil || in.Start.Before(best.Start) {
				best = in
			}
		}
	}
	return best
}

func (r *RootCauseResult) score(seed SeedInfo, incidents []model.Incident) {
	for _, e := range seed.Events {
		if !e.IsAnomaly || e.Root == "" {
			continue
		}
		r.Localized++
		in := incidentFor(e, incidents)
		if in == nil || in.RootCause == nil {
			continue
		}
		depth := len(strings.Split(e.Root, "/"))
		d := r.ByDepth[depth]
		d[0]++
		r.Explained++
		truth := rootKey(e.Root)
		c := Candidates(in.RootCause, 3)
		for i, k := range c {
			if k == truth {
				if i == 0 {
					r.Top1++
					d[1]++
				}
				r.Top3++
				break
			}
		}
		if len(c) > 0 && related(c[0], truth) {
			r.Partial++
		}
		r.ByDepth[depth] = d
	}
}

func (r *RootCauseResult) finish() {
	if r.Explained > 0 {
		r.Top1Rate = round3(float64(r.Top1) / float64(r.Explained))
		r.Top3Rate = round3(float64(r.Top3) / float64(r.Explained))
	}
}
