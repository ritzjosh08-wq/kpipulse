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
	"time"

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
	logLevel slog.Level
	logJSON  bool
	webDir   string
	health   bool
}

// parseFlags layers the configuration: defaults, then the JSON file named
// by -config (or KPIPULSE_CONFIG), then KPIPULSE_* environment variables
// (and PORT), then flags the user actually passed. lookup is os.LookupEnv
// outside tests.
func parseFlags(args []string, stderr io.Writer, lookup func(string) (string, bool)) (options, error) {
	getenv := func(k, def string) string {
		if v, ok := lookup(k); ok {
			return v
		}
		return def
	}
	fs := flag.NewFlagSet("kpipulse", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", getenv("KPIPULSE_CONFIG", ""), "JSON config file (env KPIPULSE_CONFIG)")
	addr := fs.String("addr", "", "listen address (default :8080; env KPIPULSE_ADDR, or PORT for 0.0.0.0:$PORT)")
	dataDir := fs.String("data-dir", "", "directory for WAL and snapshots; empty keeps state in memory (env KPIPULSE_DATA_DIR)")
	replay := fs.String("replay", "", "replay a CSV file (ts,metric,value,dims...) into the pipeline")
	speed := fs.String("speed", "max", "replay speed, e.g. 10x, or max")
	stream := fs.String("stream", "", "read an NDJSON stream from tcp://host:port or an http(s) URL")
	pprofOn := fs.Bool("pprof", false, "serve net/http/pprof at /debug/pprof/ (env KPIPULSE_PPROF)")
	token := fs.String("auth-token", "", "bearer token for /api and /metrics (env KPIPULSE_AUTH_TOKEN)")
	level := fs.String("log-level", getenv("KPIPULSE_LOG_LEVEL", "info"), "debug, info, warn or error (env KPIPULSE_LOG_LEVEL)")
	logJSON := fs.Bool("log-json", getenv("KPIPULSE_LOG_JSON", "") == "true", "log as JSON instead of text (env KPIPULSE_LOG_JSON)")
	check := fs.Bool("check", false, "validate the configuration and exit")
	health := fs.Bool("healthcheck", false, "GET /healthz on the configured port and exit 0 if it answers 200 (Docker HEALTHCHECK; distroless has no curl)")
	showVersion := fs.Bool("version", false, "print the version and exit")
	demoOn := fs.Bool("demo", false, "start the built-in demo shop: 6 KPIs with 26h of history, then live data (env KPIPULSE_DEMO)")
	demoSpeed := fs.Float64("demo-speed", 30, "demo time compression: simulated minutes per real minute (env KPIPULSE_DEMO_SPEED)")
	public := fs.Bool("public", false, "public demo mode: synthetic data only, throttled triggers, stricter limits (env KPIPULSE_PUBLIC_MODE)")
	webDir := fs.String("web-dir", "", "serve the dashboard from this directory instead of the embedded copy (UI development)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: kpipulse [flags]\n\nPrecedence: flag > environment > config file > default.\n\nFlags:\n")
		fs.PrintDefaults()
		fmt.Fprintf(stderr, "\nEnvironment:\n")
		for _, e := range config.EnvNames() {
			fmt.Fprintf(stderr, "  %-32s %s\n", e[0], e[1])
		}
		fmt.Fprintf(stderr, "  %-32s %s\n", "ANTHROPIC_API_KEY", "enables AI incident summaries (secret; never logged)")
	}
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
	if err := config.ApplyEnv(&cfg, lookup); err != nil {
		return options{}, fmt.Errorf("environment: %w", err)
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["addr"] {
		cfg.Addr = *addr
	}
	if set["data-dir"] {
		cfg.DataDir = *dataDir
	}
	if set["auth-token"] {
		cfg.Server.AuthToken = *token
	}
	if set["pprof"] {
		cfg.Server.Pprof = *pprofOn
	}
	if set["demo"] {
		cfg.Demo.Enabled = *demoOn
	}
	if set["demo-speed"] {
		cfg.Demo.Speed = *demoSpeed
	}
	if set["public"] {
		cfg.Public.Enabled = *public
	}
	cfg.ApplyPublic()
	if err := cfg.Validate(); err != nil {
		return options{}, fmt.Errorf("after environment and flag overrides: %w", err)
	}
	sp, err := ingest.ParseSpeed(*speed)
	if err != nil {
		return options{}, err
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(strings.ToUpper(*level))); err != nil {
		return options{}, fmt.Errorf("log-level: %w", err)
	}
	return options{cfg: cfg, check: *check, replay: *replay, speed: sp, stream: *stream, logLevel: lvl, logJSON: *logJSON, webDir: *webDir, health: *health}, nil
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
	opts, err := parseFlags(args, stderr, os.LookupEnv)
	if err != nil {
		return err
	}
	if opts.health {
		return healthcheck(ctx, opts.cfg.Addr, stdout)
	}
	if opts.check {
		fmt.Fprintf(stdout, "config ok: %d metrics, bucket %s, %d shards\n", len(opts.cfg.Metrics), opts.cfg.Bucket.D(), opts.cfg.Shards)
		return nil
	}
	log := newLogger(stderr, opts)
	if opts.cfg.Public.Enabled && opts.cfg.DataDir == "" {
		// The hosted demo still exercises the WAL, in a directory that
		// dies with the process: "data resets on restart" stays true even
		// where the filesystem is persistent.
		dir, err := os.MkdirTemp("", "kpipulse-")
		if err != nil {
			return fmt.Errorf("public mode data dir: %w", err)
		}
		defer os.RemoveAll(dir)
		opts.cfg.DataDir = dir
	}
	log.Info("effective config", "version", version, "metrics", len(opts.cfg.Metrics), "config", string(opts.cfg.Redacted()))
	// The key is read here and handed to the summarizer only: it is not part
	// of the config, so it is never printed, logged or sent to the browser.
	ao := AppOptions{Version: version, Logger: log, DemoSpeed: opts.cfg.Demo.Speed, AnthropicKey: os.Getenv("ANTHROPIC_API_KEY")}
	if opts.webDir != "" {
		if _, err := os.Stat(filepath.Join(opts.webDir, "index.html")); err != nil {
			return fmt.Errorf("-web-dir: %w", err)
		}
		ao.Web = os.DirFS(opts.webDir)
	}
	if opts.cfg.Server.Pprof {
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
	return app.Run(ctx, ln, RunOptions{Replay: opts.replay, ReplaySpeed: opts.speed, Stream: opts.stream, Demo: opts.cfg.Demo.Enabled})
}

// healthcheck probes the local server's /healthz.
func healthcheck(ctx context.Context, addr string, stdout io.Writer) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("healthcheck: addr %q: %w", addr, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: %s", resp.Status)
	}
	fmt.Fprintln(stdout, "ok")
	return nil
}
