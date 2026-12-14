package eval

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Thresholds are the score thresholds of the per-detector PR curves.
var Thresholds = []float64{2, 2.5, 3, 3.5, 4, 5, 6, 8, 10, 15}

// CurvePoint is one threshold of a PR curve.
type CurvePoint struct {
	Threshold float64 `json:"threshold"`
	PRF
	FPPer10k float64 `json:"fp_per_10k_clean"`
}

// Params are the ensemble settings a run used.
type Params struct {
	Threshold   float64 `json:"threshold"`
	MinVotes    int     `json:"min_votes"`
	Quorum      float64 `json:"quorum"`
	CUSUMWeight float64 `json:"cusum_weight"`
}

// ParamsOf reads the tunable settings from a config.
func ParamsOf(c config.Config) Params {
	return Params{c.Detectors.Threshold, c.Detectors.MinVotes, c.Detectors.Quorum, c.Detectors.Weights[config.DetectorCUSUM]}
}

// Apply sets the tunable settings on a config.
func (p Params) Apply(c config.Config) config.Config {
	c.Detectors.Threshold, c.Detectors.MinVotes, c.Detectors.Quorum = p.Threshold, p.MinVotes, p.Quorum
	w := make(map[string]float64, len(c.Detectors.Weights))
	for k, v := range c.Detectors.Weights {
		w[k] = v
	}
	if p.CUSUMWeight > 0 {
		w[config.DetectorCUSUM] = p.CUSUMWeight
	}
	c.Detectors.Weights = w
	return c
}

// Result is one evaluation run.
type Result struct {
	Split     string                  `json:"split"`
	Seeds     []uint64                `json:"seeds"`
	Params    Params                  `json:"params"`
	Detectors []DetectorResult        `json:"detectors"` // ensemble first
	RootCause RootCauseResult         `json:"root_cause"`
	Curves    map[string][]CurvePoint `json:"pr_curves,omitempty"` // per detector, offline score sweep
	Points    int                     `json:"points"`
	// DataMatches is false when any dataset regenerated here differs from
	// the manifest's reference bytes (another CPU architecture).
	DataMatches bool    `json:"data_matches_manifest"`
	Elapsed     float64 `json:"-"` // wall time; not saved so results.json is reproducible
	// Incidents per seed, for the LLM pass (not serialised).
	Incidents map[uint64][]model.Incident `json:"-"`
}

// Detector returns the named detector's result.
func (r *Result) Detector(name string) DetectorResult {
	for _, d := range r.Detectors {
		if d.Name == name {
			return d
		}
	}
	return DetectorResult{Name: name}
}

// Options control a run.
type Options struct {
	Curves  bool // compute per-detector PR curves
	Workers int  // seeds replayed at once (default GOMAXPROCS/2)
}

// Run replays every seed of the split ("tune", "test" or "" for all)
// through cfg and scores the result.
func Run(ctx context.Context, dir string, m Manifest, split string, cfg config.Config, o Options) (*Result, error) {
	began := time.Now()
	var seeds []SeedInfo
	for _, s := range m.Seeds {
		if split == "" || s.Split == split {
			seeds = append(seeds, s)
		}
	}
	if len(seeds) == 0 {
		return nil, fmt.Errorf("no %s seeds in the manifest", split)
	}
	if o.Workers <= 0 {
		o.Workers = max(1, runtime.GOMAXPROCS(0)/2)
	}
	type out struct {
		seed  SeedInfo
		rep   *Replayed
		rows  int
		match bool
		err   error
	}
	outs := make([]out, len(seeds))
	var wg sync.WaitGroup
	sem := make(chan struct{}, o.Workers)
	for i, s := range seeds {
		wg.Add(1)
		go func(i int, s SeedInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			rows, match, err := Load(dir, s)
			if err != nil {
				outs[i] = out{err: err}
				return
			}
			rep, err := Replay(ctx, cfg, rows, s.ScoredFrom)
			outs[i] = out{seed: s, rep: rep, rows: len(rows), match: match, err: err}
		}(i, s)
	}
	wg.Wait()

	res := &Result{Split: split, Params: ParamsOf(cfg), DataMatches: true, Incidents: map[uint64][]model.Incident{},
		RootCause: RootCauseResult{ByDepth: map[int][2]int{}}}
	totals := map[string]*tally{}
	var names []string
	curves := map[string][]*tally{}
	for _, o2 := range outs {
		if o2.err != nil {
			return nil, o2.err
		}
		res.Seeds = append(res.Seeds, o2.seed.Seed)
		res.Points += o2.rows
		res.DataMatches = res.DataMatches && o2.match
		rep := o2.rep
		res.Incidents[o2.seed.Seed] = rep.Incidents
		if names == nil {
			names = append([]string{Ensemble}, rep.Detectors...)
		}
		for _, metric := range Metrics {
			s := rep.Series[metric]
			for di, name := range names {
				fired := func(b Bucket) bool { return b.Fired }
				if di > 0 {
					k := di - 1
					fired = func(b Bucket) bool { return k < len(b.Dets) && b.Dets[k].Fired }
				}
				if totals[name] == nil {
					totals[name] = newTally()
				}
				totals[name].add(scoreSeries(o2.seed, s, fired, Step))
				if !o.Curves || di == 0 {
					continue
				}
				if curves[name] == nil {
					for range Thresholds {
						curves[name] = append(curves[name], newTally())
					}
				}
				for ti, th := range Thresholds {
					k, th := di-1, th
					curves[name][ti].add(scoreSeries(o2.seed, s, func(b Bucket) bool {
						return k < len(b.Dets) && !math.IsNaN(b.Dets[k].Score) && math.Abs(b.Dets[k].Score) >= th
					}, Step))
				}
			}
		}
		res.RootCause.score(o2.seed, rep.Incidents)
	}
	for _, n := range names {
		res.Detectors = append(res.Detectors, totals[n].result(n))
	}
	if o.Curves {
		res.Curves = map[string][]CurvePoint{}
		for n, ts := range curves {
			for i, t := range ts {
				d := t.result(n)
				res.Curves[n] = append(res.Curves[n], CurvePoint{Threshold: Thresholds[i], PRF: d.Event, FPPer10k: d.FPPer10k})
			}
		}
	}
	res.RootCause.finish()
	sort.Slice(res.Seeds, func(i, j int) bool { return res.Seeds[i] < res.Seeds[j] })
	res.Elapsed = math.Round(time.Since(began).Seconds()*10) / 10
	return res, nil
}
