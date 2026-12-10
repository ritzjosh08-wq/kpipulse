// Command kpipulse is a real-time KPI anomaly detection and root-cause
// engine.
//
//	kpipulse serve    [-config f] [-addr :8080] [-simulate] [-speed 250ms] [-data ./data] [-debug]
//	kpipulse replay   -file events.ndjson [-format text|markdown|json|html] [-config f]
//	kpipulse generate -out events.ndjson [-minutes 600] [-seed 42] [-quiet]
//	kpipulse bench    [-seeds 5] [-minutes 600] [-json]
//	kpipulse version
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/api"
	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/eval"
	"github.com/ritzjosh08-wq/kpipulse/internal/sim"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
	"github.com/ritzjosh08-wq/kpipulse/web"
)

// version is set at build time: -ldflags "-X main.version=v1.2.3".
var version = "dev"

const usage = `KPI Pulse: real-time KPI anomaly detection and root cause analysis.

Usage:
  kpipulse serve    [-config file] [-addr :8080] [-simulate] [-speed 250ms] [-data ./data] [-debug]
  kpipulse replay   -file events.ndjson [-format text|markdown|json|html] [-config file]
  kpipulse generate -out events.ndjson [-minutes 600] [-seed 42] [-quiet]
  kpipulse bench    [-seeds 5] [-minutes 600] [-json]
  kpipulse version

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
		err = replay(args[1:], stdout, stderr)
	case "generate":
		err = generate(args[1:], stdout, stderr)
	case "bench":
		err = bench(args[1:], stdout, stderr)
	case "version", "-version", "--version":
		fmt.Fprintf(stdout, "kpipulse %s (%s, %s/%s)\n", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return 0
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

// envOr returns the environment variable key, or def when it is unset.
func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// ------------------------------------------------------------------ serve

// AlertsFile is the JSON format of -alerts: webhook notifiers and the
// rules that route incident events to them. Webhook URLs may reference
// environment variables ("$SLACK_WEBHOOK_URL") so secrets stay out of files.
type AlertsFile struct {
	Webhooks []WebhookSpec `json:"webhooks"`
	Rules    []alert.Rule  `json:"rules"`
}

// WebhookSpec configures one webhook notifier.
type WebhookSpec struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Format string `json:"format"` // json | slack
}

func loadAlerts(path string, log *slog.Logger) (*alert.Dispatcher, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read alerts: %w", err)
	}
	var f AlertsFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse alerts %s: %w", path, err)
	}
	var ns []alert.Notifier
	for _, w := range f.Webhooks {
		ns = append(ns, &alert.Webhook{ID: w.ID, URL: os.ExpandEnv(w.URL), Format: w.Format})
	}
	d, err := alert.NewDispatcher(f.Rules, ns, alert.Options{Logger: log})
	if err != nil {
		return nil, fmt.Errorf("alerts %s: %w", path, err)
	}
	return d, nil
}

func pprofMux() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("/debug/pprof/", pprof.Index)
	m.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	m.HandleFunc("/debug/pprof/profile", pprof.Profile)
	m.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	m.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return m
}

func serve(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", envOr("KPIPULSE_CONFIG", ""), "KPI config JSON, hot-reloaded on change (default: built-in e-commerce KPIs)")
	addr := fs.String("addr", envOr("KPIPULSE_ADDR", ":8080"), "HTTP listen address")
	dataDir := fs.String("data", envOr("KPIPULSE_DATA", ""), "directory for the write-ahead log and snapshots (default: in memory)")
	alertsPath := fs.String("alerts", envOr("KPIPULSE_ALERTS", ""), "alert rules and webhooks JSON")
	apiKey := fs.String("api-key", "", "require this X-API-Key on the API (default $KPIPULSE_API_KEY)")
	rate := fs.Float64("rate", 50, "API requests per second per client (0 = unlimited)")
	cors := fs.String("cors", "", "comma-separated origins allowed to call the API")
	baseURL := fs.String("base-url", "", "public dashboard URL used in alert links")
	simulate := fs.Bool("simulate", false, "feed the engine with simulated traffic")
	speed := fs.Duration("speed", 250*time.Millisecond, "wall-clock time per simulated minute")
	seed := fs.Int64("seed", 42, "simulator random seed")
	queue := fs.Int("queue", 100000, "ingest queue capacity")
	debug := fs.Bool("debug", false, "debug logging and pprof at /debug/pprof/")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *apiKey == "" {
		*apiKey = os.Getenv("KPIPULSE_API_KEY")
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
	opts := engine.Options{Logger: log, BaseURL: *baseURL}
	if *alertsPath != "" {
		if opts.Alerts, err = loadAlerts(*alertsPath, log); err != nil {
			return err
		}
	}
	if *dataDir != "" {
		st, err := store.Open(store.Options{Dir: *dataDir, History: cfg.History, Logger: log})
		if err != nil {
			return fmt.Errorf("open data dir: %w", err)
		}
		defer func() {
			if err := st.Close(); err != nil {
				log.Error("close store", "err", err)
			}
		}()
		opts.Store = st
	}
	eng, err := engine.NewWith(cfg, *queue, opts)
	if err != nil {
		return err
	}
	eng.OnBucket = func(br engine.BucketResult) { logBucket(log, eng.Config(), br) }

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	engineDone := make(chan struct{})
	go func() {
		if err := eng.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("engine stopped", "err", err)
		}
		close(engineDone)
	}()
	if opts.Alerts != nil {
		go opts.Alerts.Run(ctx)
	}
	if *cfgPath != "" {
		go engine.WatchConfig(ctx, *cfgPath, 2*time.Second, log, func(c engine.Config) error {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			return eng.Reconfigure(rctx, c)
		})
	}
	if *simulate {
		go simulateTraffic(ctx, eng, *seed, *speed, log)
	}

	apiOpts := api.Options{Static: web.Handler(), Logger: log, APIKey: *apiKey, RateLimit: *rate, Version: version}
	if *cors != "" {
		apiOpts.CORSOrigins = strings.Split(*cors, ",")
	}
	if *debug {
		apiOpts.Pprof = pprofMux()
	}
	log.Info("kpipulse listening", "addr", ln.Addr().String(), "version", version, "kpis", len(cfg.KPIs),
		"bucket", cfg.Bucket.D(), "persistent", *dataDir != "", "auth", *apiKey != "", "simulate", *simulate, "pprof", *debug)

	serveErr := api.New(eng, apiOpts).Serve(ctx, ln, 10*time.Second)
	stop()
	<-engineDone
	log.Info("stopped", "events", eng.Metrics.EventsIngested.Load(), "windows", eng.Metrics.Windows.Load(),
		"anomalies", eng.Metrics.Anomalies.Load(), "incidents", eng.Metrics.Incidents.Load())
	return serveErr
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
// appear after 300, 450 and 520 ticks.
func simulateTraffic(ctx context.Context, eng *engine.Engine, seed int64, speed time.Duration, log *slog.Logger) {
	start := time.Now().UTC().Truncate(24 * time.Hour)
	g := sim.New(sim.Config{Start: start, Seed: seed})
	log.Info("simulator started", "sim_start", start.Format(time.RFC3339), "speed", speed,
		"android_outage_after", time.Duration(sim.AndroidOutage.StartMinute)*speed,
		"bot_traffic_after", time.Duration(sim.BotTraffic.StartMinute)*speed,
		"eu_latency_after", time.Duration(sim.EUCheckoutLatency.StartMinute)*speed)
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

func replay(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("file", "", `NDJSON events file ("-" for stdin)`)
	format := fs.String("format", "text", "report format: text, markdown, json or html")
	cfgPath := fs.String("config", "", "KPI config JSON (default: built-in e-commerce KPIs)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("replay: -file is required")
	}
	write, ok := reportWriters[*format]
	if !ok {
		return fmt.Errorf("replay: unknown format %q (want text, markdown, json or html)", *format)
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
	began := time.Now()
	dec := json.NewDecoder(bufio.NewReaderSize(in, 1<<20))
	for n := 1; ; n++ {
		var ev stream.Event
		if err := dec.Decode(&ev); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return fmt.Errorf("replay: event %d: %w", n, err)
		}
		if p.Ingest(ev) != nil {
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

// ------------------------------------------------------------------ bench

// bench replays simulated days with known incidents through the full
// pipeline and reports throughput and accuracy against ground truth.
func bench(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	seeds := fs.Int("seeds", 5, "number of simulated runs (seeds 1..n)")
	minutes := fs.Int("minutes", 600, "simulated minutes per run")
	cfgPath := fs.String("config", "", "KPI config JSON (default: built-in e-commerce KPIs)")
	asJSON := fs.Bool("json", false, "print the summary as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *seeds <= 0 || *minutes <= eval.Warmup {
		return fmt.Errorf("bench: need -seeds > 0 and -minutes > %d", eval.Warmup)
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	var results []eval.Result
	for s := 1; s <= *seeds; s++ {
		r, err := eval.Run(cfg, sim.Config{Seed: int64(s)}, *minutes)
		if err != nil {
			return fmt.Errorf("bench seed %d: %w", s, err)
		}
		if !*asJSON {
			fmt.Fprintf(stderr, "seed %d: %d events in %s, P %.3f R %.3f, %d false incidents\n", s, r.Events,
				r.Elapsed.Round(time.Millisecond), r.Points.Precision(), r.Points.Recall(), len(r.FalseIncidents))
		}
		results = append(results, r)
	}
	sum := eval.Summarize(results)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(sum)
	}
	fmt.Fprintf(stdout, "\nKPI Pulse %s · %s %s/%s · %d CPUs\n\n%s", version, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), sum)
	return nil
}
