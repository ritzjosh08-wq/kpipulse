package eval

import (
	"context"
	"sort"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
)

// Grid is the ensemble settings the tuning sweep tries.
type Grid struct {
	Thresholds   []float64
	MinVotes     []int
	Quorums      []float64
	CUSUMWeights []float64 // CUSUM is the one detector that sees slow change
}

// DefaultGrid brackets the shipped defaults (threshold 4, 2 votes, quorum
// 0.45, CUSUM weight 0.75 of 4.25). Root-cause depth 3 was tried and
// changed nothing on the tune split, so it is not swept.
func DefaultGrid() Grid {
	return Grid{
		Thresholds:   []float64{3, 3.5, 4, 4.5, 5, 6},
		MinVotes:     []int{1, 2, 3},
		Quorums:      []float64{0.25, 0.45, 0.6},
		CUSUMWeights: []float64{0.75, 1.5, 3},
	}
}

// SweepPoint is one setting of the sweep, scored on the tuning split.
type SweepPoint struct {
	Params   Params  `json:"params"`
	Event    PRF     `json:"event"`
	FPPer10k float64 `json:"fp_per_10k_clean"`
	Delay    float64 `json:"delay_median_min"`
	RCTop1   float64 `json:"rc_top1"`
}

// Sweep scores every grid setting with a full replay of the tuning split.
func Sweep(ctx context.Context, dir string, m Manifest, base config.Config, g Grid) ([]SweepPoint, error) {
	var out []SweepPoint
	for _, th := range g.Thresholds {
		for _, mv := range g.MinVotes {
			for _, q := range g.Quorums {
				for _, cw := range g.CUSUMWeights {
					p := Params{Threshold: th, MinVotes: mv, Quorum: q, CUSUMWeight: cw}
					r, err := Run(ctx, dir, m, "tune", p.Apply(base), Options{})
					if err != nil {
						return nil, err
					}
					e := r.Detector(Ensemble)
					out = append(out, SweepPoint{Params: p, Event: e.Event, FPPer10k: e.FPPer10k, Delay: e.DelayMedian, RCTop1: r.RootCause.Top1Rate})
				}
			}
		}
	}
	return out, nil
}

// MinPrecision is the precision floor for picking a setting: an alert that
// is wrong one time in four trains people to ignore it, whatever the F1.
const MinPrecision = 0.9

// Best picks the setting with the highest event F1 on the tuning split
// among those with precision of at least minPrecision (0 for no floor);
// ties: fewer false alarms, then closest to the shipped threshold, then
// the better root-cause top-1. With no setting above the floor it returns
// the most precise one.
func Best(points []SweepPoint, shipped Params, minPrecision float64) SweepPoint {
	var ps []SweepPoint
	for _, p := range points {
		if p.Event.Precision >= minPrecision {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		ps = append(ps, points...)
		sort.SliceStable(ps, func(i, j int) bool { return ps[i].Event.Precision > ps[j].Event.Precision })
		return ps[0]
	}
	dist := func(p Params) float64 {
		d := p.Threshold - shipped.Threshold
		if d < 0 {
			d = -d
		}
		return d
	}
	sort.SliceStable(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		switch {
		case a.Event.F1 != b.Event.F1:
			return a.Event.F1 > b.Event.F1
		case a.FPPer10k != b.FPPer10k:
			return a.FPPer10k < b.FPPer10k
		case dist(a.Params) != dist(b.Params):
			return dist(a.Params) < dist(b.Params)
		}
		return a.RCTop1 > b.RCTop1
	})
	return ps[0]
}
