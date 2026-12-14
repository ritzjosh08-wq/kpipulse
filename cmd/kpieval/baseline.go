package main

import (
	"fmt"

	"github.com/ritzjosh08-wq/kpipulse/internal/eval"
)

// Baseline is the committed reference (docs/eval/baseline.json) that the
// CI regression gate compares against.
type Baseline struct {
	GeneratorVersion string      `json:"generator_version"`
	Params           eval.Params `json:"params"`
	Seeds            []uint64    `json:"seeds"`
	EnsembleF1       float64     `json:"ensemble_event_f1"`
	Precision        float64     `json:"ensemble_event_precision"`
	Recall           float64     `json:"ensemble_event_recall"`
	FPPer10k         float64     `json:"ensemble_fp_per_10k_clean"`
	RCTop1           float64     `json:"rc_top1"`
	RCTop3           float64     `json:"rc_top3"`
}

// BaselineOf extracts the gated numbers from a test-split result.
func BaselineOf(r *eval.Result) Baseline {
	e := r.Detector(eval.Ensemble)
	return Baseline{GeneratorVersion: eval.GeneratorVersion, Params: r.Params, Seeds: r.Seeds, EnsembleF1: e.Event.F1,
		Precision: e.Event.Precision, Recall: e.Event.Recall, FPPer10k: e.FPPer10k, RCTop1: r.RootCause.Top1Rate, RCTop3: r.RootCause.Top3Rate}
}

// Compare returns one line per gated number; the first line starts with
// "FAIL" when any of them dropped by more than maxDrop.
func Compare(base, cur Baseline, maxDrop float64) []string {
	type row struct {
		name      string
		was, now  float64
		gated     bool
		lowerGood bool
	}
	rows := []row{
		{"ensemble event F1", base.EnsembleF1, cur.EnsembleF1, true, false},
		{"root-cause top-1", base.RCTop1, cur.RCTop1, true, false},
		{"ensemble precision", base.Precision, cur.Precision, false, false},
		{"ensemble recall", base.Recall, cur.Recall, false, false},
		{"root-cause top-3", base.RCTop3, cur.RCTop3, false, false},
		{"false alarms / 10k clean points", base.FPPer10k, cur.FPPer10k, false, true},
	}
	var out []string
	failed := false
	if base.GeneratorVersion != cur.GeneratorVersion {
		out = append(out, fmt.Sprintf("note: baseline from %s, data from %s; update the baseline with make eval-update-baseline", base.GeneratorVersion, cur.GeneratorVersion))
	}
	for _, r := range rows {
		status := "ok  "
		if r.gated && r.was-r.now > maxDrop+1e-9 {
			status, failed = "FAIL", true
		} else if !r.gated {
			status = "info"
		}
		out = append(out, fmt.Sprintf("%s %-32s %.3f -> %.3f (%+.3f)", status, r.name, r.was, r.now, r.now-r.was))
	}
	if failed {
		out = append([]string{fmt.Sprintf("FAIL: accuracy dropped by more than %.2f against the baseline", maxDrop)}, out...)
	} else {
		out = append([]string{fmt.Sprintf("ok: within %.2f of the baseline", maxDrop)}, out...)
	}
	return out
}
