package detect

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// bandPriority picks whose expected value and band the ensemble reports:
// the most informed warm detector.
var bandPriority = []string{config.DetectorSeasonal, config.DetectorEWMA, config.DetectorRobustZ, config.DetectorCUSUM}

// Ensemble is a weighted vote over detectors. A point is anomalous when
//
//   - the weight of warm detectors voting in the majority direction is at
//     least quorum × the total weight of warm detectors, and
//   - at least min_votes detectors vote (fewer if fewer are warm).
//
// Detectors that are not Warm neither vote nor count towards the total.
// The ensemble itself implements Detector.
type Ensemble struct {
	dets    []Detector
	weights []float64
	quorum  float64
	votes   int
	thr     float64
	// Last holds every detector's latest evaluation, in detector order.
	Last []model.Anomaly
	// LastFired holds which detectors voted on the latest point.
	LastFired []bool
}

// NewEnsemble builds the detectors named in names.
func NewEnsemble(names []string, c config.DetectorConfig, step time.Duration) (*Ensemble, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("ensemble needs at least one detector")
	}
	e := &Ensemble{quorum: c.Quorum, votes: max(c.MinVotes, 1), thr: c.Threshold}
	for _, n := range names {
		d, err := New(n, c)
		if err != nil {
			return nil, err
		}
		if s, ok := d.(interface{ SetStep(time.Duration) }); ok {
			s.SetStep(step)
		}
		w, ok := c.Weights[n]
		if !ok {
			w = 1
		}
		e.dets = append(e.dets, d)
		e.weights = append(e.weights, w)
	}
	e.Last = make([]model.Anomaly, len(e.dets))
	e.LastFired = make([]bool, len(e.dets))
	return e, nil
}

// Detectors returns the member detectors.
func (e *Ensemble) Detectors() []Detector { return e.dets }

// Name implements Detector.
func (e *Ensemble) Name() string { return "ensemble" }

// Warm reports whether any member is warm.
func (e *Ensemble) Warm() bool {
	for _, d := range e.dets {
		if d.Warm() {
			return true
		}
	}
	return false
}

// Update implements Detector. The returned anomaly carries the band of the
// best warm detector, a score that is the weighted mean of the voters'
// scores, the voters' names joined by "+", and a severity.
func (e *Ensemble) Update(p model.Point) (model.Anomaly, bool) {
	var warmW, upW, downW float64
	warm, upN, downN := 0, 0, 0
	for i, d := range e.dets {
		isWarm := d.Warm() // before Update: a detector warming on this point does not vote yet
		a, fired := d.Update(p)
		e.Last[i], e.LastFired[i] = a, fired && isWarm
		if !isWarm {
			continue
		}
		warm++
		warmW += e.weights[i]
		if e.LastFired[i] {
			if a.Score >= 0 {
				upW += e.weights[i]
				upN++
			} else {
				downW += e.weights[i]
				downN++
			}
		}
	}
	out := e.band(p)
	if warm == 0 || warmW == 0 {
		return out, false
	}
	dirW, dirN, up := upW, upN, true
	if downW > upW {
		dirW, dirN, up = downW, downN, false
	}
	minVotes := min(e.votes, warm)
	if dirN < minVotes || dirW < e.quorum*warmW {
		return out, false
	}
	var names []string
	var score, sw float64
	for i, d := range e.dets {
		if e.LastFired[i] && (e.Last[i].Score >= 0) == up {
			names = append(names, d.Name())
			score += e.weights[i] * e.Last[i].Score
			sw += e.weights[i]
		}
	}
	sort.Strings(names)
	out.Detector = strings.Join(names, "+")
	out.Score = score / sw
	out.Severity = severity(out.Score, dirW/warmW, e.thr)
	return out, true
}

// band returns the evaluation of the highest-priority warm detector, or of
// the first detector that has an expected value.
func (e *Ensemble) band(p model.Point) model.Anomaly {
	for _, name := range bandPriority {
		for i, d := range e.dets {
			if d.Name() == name && d.Warm() && !math.IsNaN(e.Last[i].Expected) {
				a := e.Last[i]
				a.Detector = e.Name()
				return a
			}
		}
	}
	for i := range e.dets {
		if !math.IsNaN(e.Last[i].Expected) {
			a := e.Last[i]
			a.Detector = e.Name()
			return a
		}
	}
	nan := math.NaN()
	return model.Anomaly{Metric: p.Metric, TS: p.TS, Value: p.Value, Expected: nan, Lower: nan, Upper: nan, Score: nan, Detector: e.Name()}
}

// severity grades an anomaly by how far past the threshold it is and how
// much of the ensemble agreed.
func severity(score, agreement, thr float64) model.Severity {
	s := math.Abs(score) / thr
	switch {
	case s >= 2.5 || (s >= 1.5 && agreement >= 0.9):
		return model.SeverityCritical
	case s >= 1.5 || agreement >= 0.75:
		return model.SeverityWarning
	default:
		return model.SeverityInfo
	}
}
