// Command kpipulse runs the KPI Pulse anomaly detection and root-cause
// engine.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "kpipulse:", err)
		}
		os.Exit(1)
	}
}

// options holds the parsed command line.
type options struct {
	cfg   config.Config
	check bool
}

// parseFlags loads the config file named by -config and applies flag
// overrides on top of it. Flags win over the file, which wins over defaults.
func parseFlags(args []string, stderr io.Writer) (options, error) {
	fs := flag.NewFlagSet("kpipulse", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("config", os.Getenv("KPIPULSE_CONFIG"), "JSON config file")
	addr := fs.String("addr", "", "listen address (overrides config)")
	dataDir := fs.String("data-dir", "", "directory for WAL and snapshots (overrides config)")
	check := fs.Bool("check", false, "validate the configuration and exit")
	showVersion := fs.Bool("version", false, "print the version and exit")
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
	if err := cfg.Validate(); err != nil {
		return options{}, fmt.Errorf("after flag overrides: %w", err)
	}
	return options{cfg: cfg, check: *check}, nil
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
	<-ctx.Done()
	return nil
}
