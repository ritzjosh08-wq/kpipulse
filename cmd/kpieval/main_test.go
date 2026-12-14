package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ritzjosh08-wq/kpipulse/internal/eval"
)

func TestRun(t *testing.T) {
	data := t.TempDir()
	if _, err := eval.WriteDir(data, 2, 2, "test"); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	base := filepath.Join(out, "baseline.json")
	noKey := func(string) string { return "" }
	runArgs := func(args ...string) (string, error) {
		var stdout, stderr strings.Builder
		err := run(context.Background(), append([]string{"-data", data, "-baseline", base}, args...), &stdout, &stderr, noKey)
		return stdout.String() + stderr.String(), err
	}

	if s, err := runArgs("-out", out, "-update-baseline"); err != nil || !strings.Contains(s, "| **ensemble** |") {
		t.Fatalf("first run: %v\n%s", err, s)
	}
	for _, f := range []string{"results.json", "pr_curves.svg", "f1_by_type.svg", "baseline.json"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := runArgs("-check"); err != nil || !strings.Contains(s, "ok: within 0.02") {
		t.Fatalf("check against itself: %v\n%s", err, s)
	}

	// a baseline 0.05 better than today fails the gate
	var b Baseline
	raw, _ := os.ReadFile(base)
	json.Unmarshal(raw, &b)
	b.EnsembleF1 += 0.05
	raw, _ = json.Marshal(b)
	os.WriteFile(base, raw, 0o644)
	if s, err := runArgs("-check"); !errors.Is(err, errRegression) || !strings.Contains(s, "FAIL ensemble event F1") {
		t.Fatalf("regression not caught: %v\n%s", err, s)
	}

	if _, err := runArgs("-with-llm"); err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Fatalf("with-llm without key: %v", err)
	}
	if _, err := runArgs("-data", t.TempDir()); err == nil {
		t.Fatal("missing manifest accepted")
	}
}

func TestCompare(t *testing.T) {
	base := Baseline{GeneratorVersion: eval.GeneratorVersion, EnsembleF1: 0.8, RCTop1: 0.8, Precision: 0.9, FPPer10k: 10}
	tests := []struct {
		name string
		cur  func(Baseline) Baseline
		fail bool
	}{
		{"same", func(b Baseline) Baseline { return b }, false},
		{"F1 down 0.02 exactly", func(b Baseline) Baseline { b.EnsembleF1 -= 0.02; return b }, false},
		{"F1 down 0.03", func(b Baseline) Baseline { b.EnsembleF1 -= 0.03; return b }, true},
		{"top-1 down 0.1", func(b Baseline) Baseline { b.RCTop1 -= 0.1; return b }, true},
		{"precision is reported, not gated", func(b Baseline) Baseline { b.Precision -= 0.2; return b }, false},
		{"improvements pass", func(b Baseline) Baseline { b.EnsembleF1 += 0.1; return b }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msgs := Compare(base, tt.cur(base), 0.02)
			if strings.HasPrefix(msgs[0], "FAIL") != tt.fail {
				t.Fatalf("%v", msgs)
			}
		})
	}
	other := base
	other.GeneratorVersion = "eval-gen/0"
	if msgs := Compare(other, base, 0.02); !strings.Contains(strings.Join(msgs, "\n"), "update the baseline") {
		t.Fatalf("version note missing: %v", msgs)
	}
}
