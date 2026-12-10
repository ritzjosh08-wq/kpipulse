// Command kpipulse is a real-time KPI anomaly detection and root-cause
// engine.
//
//	kpipulse serve    [-config f] [-addr :8080] [-simulate] [-speed 250ms] [-debug]
//	kpipulse replay   -file events.ndjson [-format text|markdown|json] [-config f]
//	kpipulse generate -out events.ndjson [-minutes 600] [-seed 42] [-quiet]
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/api"
	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/sim"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
	"github.com/ritzjosh08-wq/kpipulse/web"
)

const usage = `KPI Pulse: real-time KPI anomaly detection and root cause analysis.

Usage:
  kpipulse serve    [-config file] [-addr :8080] [-simulate] [-speed 250ms] [-debug]
  kpipulse replay   -file events.ndjson [-format text|markdown|json] [-config file]
  kpipulse generate -out events.ndjson [-minutes 600] [-seed 42] [-quiet]

Run "kpipulse <command> -h" for the flags of a command.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run dispatches a subcommand and returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "serve":
		err = serve(args[1:], stderr)
	case "replay":
		err = replay(args[1:], stdout)
	case "generate":
		err = generate(args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func loadConfig(path string) (engine.Config, error) {
	if path == "" {
		return engine.DefaultConfig(), nil
	}
	return engine.LoadConfig(path)
}

// ------------------------------------------------------------------ serve

func serve(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "KPI config JSON (default: built-in e-commerce KPIs)")
	addr := fs.String("addr", ":8080", "HTTP listen address")
	simulate := fs.Bool("simulate", false, "feed the engine with simulated traffic")
	speed := fs.Duration("speed", 250*time.Millisecond, "wall-clock time per simulated minute")
	seed := fs.Int64("seed", 42, "simulator random seed")
	queue := fs.Int("queue", 100000, "ingest queue capacity")
	debug := fs.Bool("debug", false, "verbose logging (every anomaly and request)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	eng, err := engine.New(cfg, *queue)
	if err != nil {
		return err
	}
	eng.OnBucket = func(br engine.BucketResult) { logBucket(log, eng.Config(), br) }

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	engineDone := make(chan struct{})
	go func() {
		eng.Run(ctx)
		close(engineDone)
	}()
	if *simulate {
		go simulateTraffic(ctx, eng, *seed, *speed, log)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           api.New(eng, api.Options{Static: web.Handler(), Logger: log}),
		ReadHeaderTimeout: 5 * time.Second,
		// Cancelling ctx also ends open SSE streams, so Shutdown is quick.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Info("kpipulse listening", "addr", *addr, "kpis", len(cfg.KPIs), "bucket", cfg.Bucket.D(), "simulate", *simulate)

	select {
	case err := <-serveErr:
		stop()
		<-engineDone
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Warn("http shutdown", "err", err)
	}
	<-engineDone
	log.Info("stopped", "events", eng.Metrics.EventsIngested.Load(), "windows", eng.Metrics.Windows.Load(),
		"anomalies", eng.Metrics.Anomalies.Load(), "incidents", eng.Metrics.Incidents.Load())
	return nil
}

// logBucket writes incident lifecycle events (and anomalies in debug mode).
func logBucket(log *slog.Logger, cfg engine.Config, br engine.BucketResult) {
	for _, a := range br.Anomalies {
		log.Debug("anomaly", "id", a.ID, "kpi", a.KPI, "value", a.Value, "expected", a.Expected,
			"score", a.Score, "severity", a.Severity, "cause", engine.Describe(a.Causes))
	}
	for _, inc := range br.Incidents {
		switch {
		case inc.Status == engine.StatusOpen && inc.Buckets == cfg.MinIncidentBuckets:
			log.Warn("incident opened", "id", inc.ID, "kpi", inc.KPI, "direction", inc.Direction,
				"severity", inc.Severity, "start", inc.Start.Format("15:04"), "cause", inc.TopCause)
		case inc.Status == engine.StatusResolved:
			attrs := []any{"id", inc.ID, "kpi", inc.KPI, "severity", inc.Severity,
				"window", inc.Start.Format("15:04") + "-" + inc.End.Format("15:04"), "buckets", inc.Buckets}
			if inc.ImpactMeasure != "" {
				attrs = append(attrs, "impact", fmt.Sprintf("%.0f %s", float64(inc.Impact), inc.ImpactMeasure))
			}
			log.Info("incident resolved", append(attrs, "cause", inc.TopCause)...)
		}
	}
}

// simulateTraffic plays simulated minutes into the engine, one per tick.
// Simulated time starts at midnight UTC today, so the scripted incidents
// appear after 300 and 450 ticks.
func simulateTraffic(ctx context.Context, eng *engine.Engine, seed int64, speed time.Duration, log *slog.Logger) {
	start := time.Now().UTC().Truncate(24 * time.Hour)
	g := sim.New(sim.Config{Start: start, Seed: seed})
	log.Info("simulator started", "sim_start", start.Format(time.RFC3339), "speed", speed,
		"android_outage_after", time.Duration(sim.AndroidOutage.StartMinute)*speed,
		"bot_traffic_after", time.Duration(sim.BotTraffic.StartMinute)*speed)
	tick := time.NewTicker(speed)
	defer tick.Stop()
	for {
		for _, e := range g.Next() {
			for {
				err := eng.Ingest(e)
				if !errors.Is(err, engine.ErrBackpressure) {
					break
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// ----------------------------------------------------------------- replay

func replay(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	file := fs.String("file", "", `NDJSON events file ("-" for stdin)`)
	format := fs.String("format", "text", "report format: text, markdown or json")
	cfgPath := fs.String("config", "", "KPI config JSON (default: built-in e-commerce KPIs)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("replay: -file is required")
	}
	write, ok := reportWriters[*format]
	if !ok {
		return fmt.Errorf("replay: unknown format %q (want text, markdown or json)", *format)
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	p, err := engine.NewPipeline(cfg)
	if err != nil {
		return err
	}

	var in io.Reader = os.Stdin
	if *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}

	var from, to time.Time
	var invalid int
	began := time.Now()
	dec := json.NewDecoder(bufio.NewReaderSize(in, 1<<20))
	for n := 1; ; n++ {
		var ev stream.Event
		if err := dec.Decode(&ev); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("replay: event %d: %w", n, err)
		}
		if p.Ingest(ev) != nil {
			invalid++
			continue
		}
		if from.IsZero() || ev.Time.Before(from) {
			from = ev.Time
		}
		if ev.Time.After(to) {
			to = ev.Time
		}
	}
	p.Flush()
	rep := buildReport(p, from, to, time.Since(began))
	return write(stdout, rep)
}

// --------------------------------------------------------------- generate

func generate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "events.ndjson", `output file ("-" for stdout)`)
	minutes := fs.Int("minutes", 600, "simulated minutes to generate")
	seed := fs.Int64("seed", 42, "random seed")
	quiet := fs.Bool("quiet", false, "no scripted incidents")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *minutes <= 0 {
		return errors.New("generate: -minutes must be positive")
	}

	var w io.Writer = stdout
	var f *os.File
	if *out != "-" {
		var err error
		if f, err = os.Create(*out); err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	bw := bufio.NewWriterSize(w, 1<<20)
	enc := json.NewEncoder(bw)
	g := sim.New(sim.Config{Seed: *seed, Quiet: *quiet})
	count := 0
	for g.Minute() < *minutes {
		for _, e := range g.Next() {
			if err := enc.Encode(e); err != nil {
				return err
			}
			count++
		}
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if f != nil {
		if err := f.Close(); err != nil {
			return err
		}
	}
	fmt.Fprintf(stderr, "wrote %d events (%d minutes, seed %d) to %s\n", count, *minutes, *seed, *out)
	if !*quiet {
		for _, inc := range sim.Incidents() {
			if inc.StartMinute < *minutes {
				fmt.Fprintf(stderr, "  scripted: %s at %s for %d min\n", inc.Description,
					g.Time(inc.StartMinute).Format("15:04"), inc.Minutes)
			}
		}
	}
	return nil
}
