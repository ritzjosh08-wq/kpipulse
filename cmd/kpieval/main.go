// Command kpieval measures detection and root-cause accuracy on the
// labelled datasets from `kpigen -mode=eval`, replaying them through the
// real pipeline.
//
//	kpieval                         # test split, shipped settings; Markdown to stdout
//	kpieval -tune -out docs/eval    # also sweep on the tune split, write results.json and SVG charts
//	kpieval -with-llm               # also summarise the explained incidents (needs ANTHROPIC_API_KEY)
//	kpieval -check                  # fail if F1 or root-cause top-1 fell > 0.02 below docs/eval/baseline.json
//	kpieval -nab testdata/nab       # ensemble on the Numenta Anomaly Benchmark (make eval-nab)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/eval"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv)
	if errors.Is(err, errRegression) {
		os.Exit(2)
	}
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "kpieval:", err)
		os.Exit(1)
	}
}

var errRegression = errors.New("accuracy regression")

type options struct {
	data, out, baseline, nab string
	tune, withLLM, check     bool
	update                   bool
	maxDrop                  float64
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) error {
	var o options
	fs := flag.NewFlagSet("kpieval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.data, "data", "testdata/eval", "dataset directory with MANIFEST.json (CSV files are regenerated when missing)")
	fs.StringVar(&o.out, "out", "", "write results.json, pr_curves.svg and f1_by_type.svg here (e.g. docs/eval)")
	fs.BoolVar(&o.tune, "tune", false, "sweep ensemble settings on the tune split and score the best on the test split")
	fs.BoolVar(&o.withLLM, "with-llm", false, "summarise explained incidents with Claude (ANTHROPIC_API_KEY; KPIPULSE_LLM_MODEL/EFFORT/BASE_URL)")
	fs.StringVar(&o.baseline, "baseline", "docs/eval/baseline.json", "baseline for -check and -update-baseline")
	fs.BoolVar(&o.check, "check", false, "exit 2 if ensemble F1 or root-cause top-1 is more than -max-drop below the baseline")
	fs.BoolVar(&o.update, "update-baseline", false, "write the test-split result as the new baseline")
	fs.Float64Var(&o.maxDrop, "max-drop", 0.02, "allowed drop for -check")
	fs.StringVar(&o.nab, "nab", "", "also score the ensemble on a NAB checkout (see make eval-nab)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	m, err := eval.ReadManifest(o.data)
	if err != nil {
		return err
	}
	cfg := eval.Config()
	rep := &eval.Report{GeneratorVersion: m.GeneratorVersion, Grace: eval.Grace.String(), MergeGap: eval.MergeGap}
	fmt.Fprintf(stderr, "replaying the test split (%s)…\n", o.data)
	if rep.Test, err = eval.Run(ctx, o.data, m, "test", cfg, eval.Options{Curves: true}); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "  %d points in %.1fs\n", rep.Test.Points, rep.Test.Elapsed)

	if o.tune {
		fmt.Fprintln(stderr, "sweeping ensemble settings on the tune split…")
		began := time.Now()
		if rep.Sweep, err = eval.Sweep(ctx, o.data, m, cfg, eval.DefaultGrid()); err != nil {
			return err
		}
		best := eval.Best(rep.Sweep, eval.ParamsOf(cfg), eval.MinPrecision)
		bestF1 := eval.Best(rep.Sweep, eval.ParamsOf(cfg), 0)
		rep.Best, rep.BestF1 = &best, &bestF1
		fmt.Fprintf(stderr, "  %d settings in %s; best on tune with precision >= %.2f: %+v (F1 %.3f); by F1 alone: %+v (F1 %.3f)\n",
			len(rep.Sweep), time.Since(began).Round(time.Second), eval.MinPrecision, best.Params, best.Event.F1, bestF1.Params, bestF1.Event.F1)
		if rep.Tuned, err = eval.Run(ctx, o.data, m, "test", best.Params.Apply(cfg), eval.Options{}); err != nil {
			return err
		}
		if rep.TunedF1, err = eval.Run(ctx, o.data, m, "test", bestF1.Params.Apply(cfg), eval.Options{}); err != nil {
			return err
		}
	}

	if o.withLLM {
		key := getenv("ANTHROPIC_API_KEY")
		if key == "" {
			return errors.New("-with-llm needs ANTHROPIC_API_KEY in the environment")
		}
		ccfg := summarize.ClaudeConfig{APIKey: key, Model: getenv("KPIPULSE_LLM_MODEL"), Effort: getenv("KPIPULSE_LLM_EFFORT"),
			BaseURL: getenv("KPIPULSE_LLM_BASE_URL"), Timeout: 30 * time.Second}
		fmt.Fprintln(stderr, "summarising explained incidents with Claude…")
		l := eval.Summarize(ctx, m, rep.Test, func(sm *summarize.Metrics) (summarize.Summarizer, string) {
			ccfg.Metrics = sm
			c := summarize.NewClaude(ccfg)
			return c, c.Model()
		})
		rep.LLM = &l
	}

	rep.Markdown(stdout)

	if o.nab != "" {
		series, err := eval.ReadNAB(o.nab)
		if err != nil {
			return fmt.Errorf("nab: %w (run make eval-nab first)", err)
		}
		nr, err := eval.RunNAB(ctx, series, config.Default())
		if err != nil {
			return err
		}
		e := nr.Ensemble
		fmt.Fprintf(stdout, "\n### NAB (ensemble, %d files, this package's event scoring, not NAB's score)\n\n", nr.Files)
		fmt.Fprintln(stdout, "| Precision | Recall | F1 | Windows | False alarm events | Delay median |")
		fmt.Fprintln(stdout, "|---:|---:|---:|---:|---:|---:|")
		fmt.Fprintf(stdout, "| %.3f | %.3f | %.3f | %d | %d | %.0f min |\n", e.Event.Precision, e.Event.Recall, e.Event.F1, e.Windows, e.FalseEvents, e.DelayMedian)
		if len(nr.Skipped) > 0 {
			fmt.Fprintf(stdout, "\nSkipped (sampling interval is not a supported bucket): %s\n", strings.Join(nr.Skipped, ", "))
		}
	}

	if o.out != "" {
		if err := writeOutputs(o.out, rep); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "wrote %s\n", filepath.Join(o.out, "results.json"))
	}
	cur := BaselineOf(rep.Test)
	if o.update {
		if err := writeJSON(o.baseline, cur); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "wrote %s\n", o.baseline)
	}
	if o.check {
		var base Baseline
		b, err := os.ReadFile(o.baseline)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &base); err != nil {
			return fmt.Errorf("%s: %w", o.baseline, err)
		}
		msgs := Compare(base, cur, o.maxDrop)
		for _, msg := range msgs {
			fmt.Fprintln(stderr, msg)
		}
		if len(msgs) > 0 && strings.HasPrefix(msgs[0], "FAIL") {
			return errRegression
		}
	}
	return nil
}

func writeOutputs(dir string, rep *eval.Report) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, "results.json"), rep); err != nil {
		return err
	}
	for name, draw := range map[string]func(io.Writer, *eval.Result){"pr_curves.svg": eval.PRCurvesSVG, "f1_by_type.svg": eval.F1ByTypeSVG} {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		draw(f, rep.Test)
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}
