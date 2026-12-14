// Command kpipulse runs the KPI Pulse real-time anomaly detection and
// root-cause engine: HTTP/NDJSON/CSV ingestion, detection, root cause,
// alerting, persistence and the live dashboard in one binary.
package main

import (
	"context"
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
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/ingest"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "kpipulse:", err)
			os.Exit(1)
		}
	}
}

// options holds the parsed command line.
type options struct {
	cfg      config.Config
	check    bool
	replay   string
	speed    float64
	stream   string
	pprof    bool
	logLevel slog.Level
	logJSON  bool
	webDir   string
	demo     bool
	demoRate float64
}

// parseFlags loads the config file named by -config and applies flag
// overrides on top of it. Flags win over the file, which wins over
// defaults.
func parseFlags(args []string, stderr io.Writer) (options, error) {
	fs := flag.NewFlagSet("kpipulse", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", os.Getenv("KPIPULSE_CONFIG"), "JSON config file (env KPIPULSE_CONFIG)")
	addr := fs.String("addr", "", "listen address (overrides config)")
	dataDir := fs.String("data-dir", "", "directory for WAL and snapshots (overrides config; empty keeps state in memory)")
	replay := fs.String("replay", "", "replay a CSV file (ts,metric,value,dims...) into the pipeline")
	speed := fs.String("speed", "max", "replay speed, e.g. 10x, or max")
	stream := fs.String("stream", "", "read an NDJSON stream from tcp://host:port or an http(s) URL")
	pprofOn := fs.Bool("pprof", false, "serve net/http/pprof at /debug/pprof/")
	token := fs.String("auth-token", os.Getenv("KPIPULSE_AUTH_TOKEN"), "bearer token for /api and /metrics (env KPIPULSE_AUTH_TOKEN)")
	level := fs.String("log-level", "info", "debug, info, warn or error")
	logJSON := fs.Bool("log-json", false, "log as JSON instead of text")
	check := fs.Bool("check", false, "validate the configuration and exit")
	showVersion := fs.Bool("version", false, "print the version and exit")
	demoOn := fs.Bool("demo", false, "start the built-in demo shop: 6 KPIs with 26h of history, then live data at -demo-speed")
	demoSpeed := fs.Float64("demo-speed", 30, "demo time compression: simulated minutes per real minute")
	webDir := fs.String("web-dir", "", "serve the dashboard from this directory instead of the embedded copy (UI development)")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if *showVersion {
		fmt.Fprintln(stderr, "kpipulse", version)
		return options{}, flag.ErrHelp
	}
	cfg, err := config.Load(*file)
	if err != nil {
		return options{}, err
	}
	if *addr != "" {
		cfg.Addr = *addr
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if *token != "" {
		cfg.Server.AuthToken = *token
	}
	if *pprofOn {
		cfg.Server.Pprof = true
	}
	if err := cfg.Validate(); err != nil {
		return options{}, fmt.Errorf("after flag overrides: %w", err)
	}
	sp, err := ingest.ParseSpeed(*speed)
	if err != nil {
		return options{}, err
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(strings.ToUpper(*level))); err != nil {
		return options{}, fmt.Errorf("log-level: %w", err)
	}
	return options{cfg: cfg, check: *check, replay: *replay, speed: sp, stream: *stream, pprof: cfg.Server.Pprof, logLevel: lvl, logJSON: *logJSON, webDir: *webDir, demo: *demoOn, demoRate: *demoSpeed}, nil
}

func newLogger(w io.Writer, o options) *slog.Logger {
	ho := &slog.HandlerOptions{Level: o.logLevel}
	if o.logJSON {
		return slog.New(slog.NewJSONHandler(w, ho))
	}
	return slog.New(slog.NewTextHandler(w, ho))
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

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	if opts.check {
		fmt.Fprintf(stdout, "config ok: %d metrics, bucket %s, %d shards\n", len(opts.cfg.Metrics), opts.cfg.Bucket.D(), opts.cfg.Shards)
		return nil
	}
	log := newLogger(stderr, opts)
	ao := AppOptions{Version: version, Logger: log, DemoSpeed: opts.demoRate}
	if opts.webDir != "" {
		if _, err := os.Stat(filepath.Join(opts.webDir, "index.html")); err != nil {
			return fmt.Errorf("-web-dir: %w", err)
		}
		ao.Web = os.DirFS(opts.webDir)
	}
	if opts.pprof {
		ao.Pprof = pprofMux()
	}
	app, err := NewApp(opts.cfg, ao)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", opts.cfg.Addr)
	if err != nil {
		return err
	}
	return app.Run(ctx, ln, RunOptions{Replay: opts.replay, ReplaySpeed: opts.speed, Stream: opts.stream, Demo: opts.demo})
}
