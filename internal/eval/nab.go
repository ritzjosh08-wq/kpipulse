package eval

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// The Numenta Anomaly Benchmark (github.com/numenta/NAB, MIT licence,
// Copyright Numenta Inc.) is not committed: `make eval-nab` downloads it
// into testdata/nab, which .gitignore excludes. Its data README names the
// original sources (NYC TLC, MnDOT and others) and states no separate
// licence for the data, so it is fetched, not redistributed.

// nabTime is NAB's timestamp layout in data files and labels.
const nabTime = "2006-01-02 15:04:05"

// NABSeries is one NAB data file with its labelled anomaly windows.
type NABSeries struct {
	Name    string // e.g. "realKnownCause/nyc_taxi.csv"
	Rows    []Row
	Events  []Event
	Step    time.Duration // median sampling interval
	Start   time.Time
	End     time.Time
	Scoring time.Time // NAB's probationary period (first 15%) is not scored
}

// ReadNAB loads every data file listed in labels/combined_windows.json
// under root (a NAB checkout). Files without windows are kept: they test
// false alarms.
func ReadNAB(root string) ([]NABSeries, error) {
	b, err := os.ReadFile(filepath.Join(root, "labels", "combined_windows.json"))
	if err != nil {
		return nil, err
	}
	var windows map[string][][2]string
	if err := json.Unmarshal(b, &windows); err != nil {
		return nil, fmt.Errorf("combined_windows.json: %w", err)
	}
	names := make([]string, 0, len(windows))
	for n := range windows {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []NABSeries
	for _, name := range names {
		f, err := os.Open(filepath.Join(root, "data", filepath.FromSlash(name)))
		if err != nil {
			return nil, err
		}
		s, err := parseNAB(name, f, windows[name])
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, s)
	}
	return out, nil
}

// parseNAB reads one NAB CSV ("timestamp,value") and its windows.
func parseNAB(name string, r io.Reader, wins [][2]string) (NABSeries, error) {
	s := NABSeries{Name: name}
	metric := strings.TrimSuffix(filepath.Base(name), ".csv")
	cr := csv.NewReader(r)
	head, err := cr.Read()
	if err != nil {
		return s, err
	}
	if len(head) < 2 || head[0] != "timestamp" || head[1] != "value" {
		return s, fmt.Errorf("header %q, want timestamp,value", head)
	}
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return s, err
		}
		ts, err := time.Parse(nabTime, rec[0])
		if err != nil {
			return s, err
		}
		v, err := strconv.ParseFloat(rec[1], 64)
		if err != nil {
			return s, err
		}
		s.Rows = append(s.Rows, Row{TS: ts, Metric: metric, Value: v})
	}
	if len(s.Rows) < 2 {
		return s, fmt.Errorf("%d rows", len(s.Rows))
	}
	sort.SliceStable(s.Rows, func(i, j int) bool { return s.Rows[i].TS.Before(s.Rows[j].TS) })
	gaps := make([]time.Duration, 0, len(s.Rows)-1)
	for i := 1; i < len(s.Rows); i++ {
		gaps = append(gaps, s.Rows[i].TS.Sub(s.Rows[i-1].TS))
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
	s.Step = gaps[len(gaps)/2]
	s.Start, s.End = s.Rows[0].TS, s.Rows[len(s.Rows)-1].TS.Add(s.Step)
	s.Scoring = s.Rows[len(s.Rows)*15/100].TS
	for i, w := range wins {
		// windows carry fractional seconds: "2014-02-19 10:50:00.000000"
		a, err1 := time.Parse(nabTime, strings.SplitN(w[0], ".", 2)[0])
		b, err2 := time.Parse(nabTime, strings.SplitN(w[1], ".", 2)[0])
		if err1 != nil || err2 != nil {
			return s, fmt.Errorf("window %d: %q", i, w)
		}
		e := Event{ID: fmt.Sprintf("%s#%d", metric, i+1), Type: "nab", Start: a, End: b.Add(s.Step), IsAnomaly: true, Share: 1}
		s.Events = append(s.Events, e)
		for k := range s.Rows {
			if !s.Rows[k].TS.Before(e.Start) && s.Rows[k].TS.Before(e.End) {
				s.Rows[k].IsAnomaly, s.Rows[k].AnomalyID, s.Rows[k].Type = true, e.ID, e.Type
			}
		}
	}
	return s, nil
}

// NABResult is the ensemble's event-level score on NAB. It uses this
// package's scoring (windows, grace, merged alarms), not NAB's own
// weighted score, so the numbers are not comparable with the NAB
// leaderboard.
type NABResult struct {
	Files    int            `json:"files"`
	Skipped  []string       `json:"skipped,omitempty"` // sampling interval not a valid bucket
	Ensemble DetectorResult `json:"ensemble"`
}

// RunNAB replays each NAB series with the shipped detector settings, one
// bucket per sampling interval and the metric averaged.
func RunNAB(ctx context.Context, series []NABSeries, base config.Config) (*NABResult, error) {
	out := &NABResult{}
	total := newTally()
	for _, s := range series {
		cfg := base
		cfg.Bucket = model.Duration(s.Step)
		cfg.Lateness = 0
		cfg.Shards = 1
		cfg.Metrics = []config.MetricConfig{{Name: s.Rows[0].Metric, Agg: "avg"}}
		if err := cfg.Validate(); err != nil {
			out.Skipped = append(out.Skipped, fmt.Sprintf("%s (%s)", s.Name, s.Step))
			continue
		}
		rep, err := Replay(ctx, cfg, s.Rows, s.Scoring)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name, err)
		}
		info := SeedInfo{File: s.Name, DayKind: "nab", Start: s.Start, ScoredFrom: s.Scoring, End: s.End, Events: s.Events}
		total.add(scoreSeries(info, rep.Series[s.Rows[0].Metric], func(b Bucket) bool { return b.Fired }, s.Step))
		out.Files++
	}
	out.Ensemble = total.result(Ensemble)
	return out, nil
}
