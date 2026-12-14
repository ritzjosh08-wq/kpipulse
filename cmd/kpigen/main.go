// Command kpigen generates KPI data for KPI Pulse: replay files, a live
// demo stream with an injected incident, and load tests.
//
//	kpigen -mode csv  -out demo.csv -backfill 48h -duration 2h -scenario payment-outage -incident-at 30m
//	kpigen -mode live -target http://localhost:8080 -backfill 48h -speed 30 -scenario payment-outage -incident-at 10m
//	kpigen -mode load -target http://localhost:8080 -rate 100000 -duration 30s
//	kpigen -mode eval -seed 1 -seeds 24 -out testdata/eval/
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/eval"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "kpigen:", err)
		os.Exit(1)
	}
}

type options struct {
	mode        string
	out         string
	target      string
	token       string
	seed        uint64
	backfill    time.Duration
	duration    time.Duration
	speed       float64
	perBucket   int
	scenario    Scenario
	incidentAt  time.Duration
	incidentFor time.Duration
	now         time.Time
	load        LoadOptions
	seeds       int
	seedSet     bool
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("kpigen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.mode, "mode", "live", "csv, ndjson, live, load or eval")
	fs.StringVar(&o.out, "out", "-", "output file for csv/ndjson (- for stdout), or directory for eval")
	fs.IntVar(&o.seeds, "seeds", 24, "eval: number of labelled datasets, seeds -seed … -seed+N-1 (odd seeds tune, even seeds test)")
	fs.StringVar(&o.target, "target", envOr("KPIGEN_TARGET", "http://localhost:8080"), "kpipulse base URL (env KPIGEN_TARGET)")
	fs.StringVar(&o.token, "token", os.Getenv("KPIPULSE_AUTH_TOKEN"), "bearer token (env KPIPULSE_AUTH_TOKEN)")
	fs.Uint64Var(&o.seed, "seed", 42, "random seed; the same seed gives the same data")
	fs.DurationVar(&o.backfill, "backfill", 48*time.Hour, "history to generate before the live part so baselines are warm")
	fs.DurationVar(&o.duration, "duration", 0, "simulated time after the backfill (csv/ndjson/live; 0 = live forever), or sending time (load)")
	fs.Float64Var(&o.speed, "speed", 30, "live: simulated seconds per real second")
	fs.IntVar(&o.perBucket, "per-bucket", 4, "points per metric and segment per minute")
	sc := fs.String("scenario", "payment-outage", "incident to inject: "+ScenarioNames())
	fs.DurationVar(&o.incidentAt, "incident-at", 10*time.Minute, "when the incident starts, after the backfill (simulated time)")
	fs.DurationVar(&o.incidentFor, "incident-for", 25*time.Minute, "how long the incident lasts (simulated time)")
	start := fs.String("now", "", "end of the backfill, RFC 3339 (default: now, rounded down to the minute)")
	fs.IntVar(&o.load.Rate, "rate", 50000, "load: points per second")
	fs.IntVar(&o.load.Metrics, "metrics", 20, "load: distinct metrics")
	fs.IntVar(&o.load.Segments, "segments", 8, "load: distinct segments per metric")
	fs.IntVar(&o.load.Workers, "workers", 8, "load: concurrent HTTP senders")
	fs.IntVar(&o.load.Batch, "batch", 1000, "load: points per request")
	fs.DurationVar(&o.load.Lateness, "lateness", time.Second, "load: the server's configured lateness")
	fs.DurationVar(&o.load.Warmup, "warmup", 3*time.Second, "load: ignore latencies during the first part of the run")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	fs.Visit(func(f *flag.Flag) { o.seedSet = o.seedSet || f.Name == "seed" })
	var ok bool
	if o.scenario, ok = Scenarios[*sc]; !ok {
		return o, fmt.Errorf("unknown scenario %q (want %s)", *sc, ScenarioNames())
	}
	o.now = time.Now().UTC().Truncate(time.Minute)
	if *start != "" {
		t, err := time.Parse(time.RFC3339, *start)
		if err != nil {
			return o, fmt.Errorf("-now: %w", err)
		}
		o.now = t.UTC().Truncate(time.Minute)
	}
	switch o.mode {
	case "csv", "ndjson", "live":
	case "eval":
		if !o.seedSet {
			o.seed = 1
		}
		if o.out == "-" {
			o.out = "testdata/eval"
		}
		if o.seeds <= 0 || o.seed == 0 {
			return o, errors.New("eval: -seed and -seeds must be positive")
		}
	case "load":
		if o.duration == 0 {
			o.duration = 30 * time.Second
		}
		if o.load.Rate <= 0 || o.load.Metrics <= 0 || o.load.Segments <= 0 || o.load.Workers <= 0 || o.load.Batch <= 0 {
			return o, errors.New("load: -rate, -metrics, -segments, -workers and -batch must be positive")
		}
	default:
		return o, fmt.Errorf("unknown -mode %q (want csv, ndjson, live, load or eval)", o.mode)
	}
	if o.speed <= 0 {
		return o, errors.New("-speed must be positive")
	}
	o.target = strings.TrimRight(o.target, "/")
	o.load.URL, o.load.Token, o.load.Duration = o.target, o.token, o.duration
	return o, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func (o options) generator() *Generator {
	from := o.now.Add(o.incidentAt)
	return NewGenerator(o.seed, o.scenario, from, from.Add(o.incidentFor), o.perBucket)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	switch o.mode {
	case "csv", "ndjson":
		w := stdout
		if o.out != "-" {
			f, err := os.Create(o.out)
			if err != nil {
				return err
			}
			defer f.Close()
			w = f
		}
		n, err := writeFile(w, o)
		if err == nil && o.out != "-" {
			fmt.Fprintf(stderr, "wrote %d points (%s of history + %s) to %s\n", n, o.backfill, o.duration, o.out)
		}
		return err
	case "live":
		return live(ctx, o, stderr)
	case "eval":
		cmd := fmt.Sprintf("kpigen -mode=eval -seed=%d -seeds=%d -out=%s", o.seed, o.seeds, o.out)
		m, err := eval.WriteDir(o.out, o.seed, o.seeds, cmd)
		if err != nil {
			return err
		}
		rows := 0
		for _, s := range m.Seeds {
			rows += s.Rows
		}
		fmt.Fprintf(stderr, "wrote %d labelled datasets (%d rows) and MANIFEST.json to %s; events: %v\n", len(m.Seeds), rows, o.out, m.Counts["events_by_type"])
		return nil
	case "load":
		fmt.Fprintf(stderr, "load test: %d points/s for %s, %d metrics x %d segments, %d workers, batches of %d → %s\n",
			o.load.Rate, o.duration, o.load.Metrics, o.load.Segments, o.load.Workers, o.load.Batch, o.target)
		rep, err := RunLoad(ctx, o.load, stderr)
		if err != nil {
			return err
		}
		printReport(stdout, o.load, rep)
		return nil
	}
	return nil
}

// writeFile writes backfill+duration minutes of points.
func writeFile(w io.Writer, o options) (int, error) {
	g := o.generator()
	bw := bufio.NewWriterSize(w, 64<<10)
	if o.mode == "csv" {
		fmt.Fprintln(bw, CSVHeader)
	}
	n := 0
	var buf []byte
	for t := o.now.Add(-o.backfill); t.Before(o.now.Add(o.duration)); t = t.Add(time.Minute) {
		for _, p := range g.Points(t) {
			if o.mode == "csv" {
				fmt.Fprintln(bw, CSVLine(p))
			} else {
				buf = AppendNDJSON(buf[:0], p)
				bw.Write(buf)
			}
			n++
		}
	}
	return n, bw.Flush()
}

// live sends the backfill as fast as the server accepts it, then streams
// simulated minutes at -speed, injecting the scenario at -incident-at.
func live(ctx context.Context, o options, log io.Writer) error {
	g := o.generator()
	s := &Sender{URL: o.target, Token: o.token, Retry: true, Client: &http.Client{Timeout: 30 * time.Second}}
	if err := waitReady(ctx, s.Client, o.target, log); err != nil {
		return err
	}
	fmt.Fprintf(log, "backfilling %s of history ending %s…\n", o.backfill, o.now.Format(time.RFC3339))
	began := time.Now()
	var batch []model.Point
	for t := o.now.Add(-o.backfill); t.Before(o.now); t = t.Add(time.Minute) {
		batch = append(batch, g.Points(t)...)
		if len(batch) >= 5000 {
			if err := s.Send(ctx, batch); err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	if err := s.Send(ctx, batch); err != nil {
		return err
	}
	fmt.Fprintf(log, "backfill done: %d points in %s\n", s.Accepted.Load(), time.Since(began).Round(time.Millisecond))
	fmt.Fprintf(log, "streaming at %gx; %s incident (%s) at %s for %s\n", o.speed, o.scenario.Name, o.scenario.Description,
		g.IncFrom.Format("15:04"), o.incidentFor)

	liveStart := time.Now()
	sim := o.now
	announced := false
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		clock := o.now.Add(time.Duration(float64(time.Since(liveStart)) * o.speed))
		for !sim.After(clock) {
			if o.duration > 0 && !sim.Before(o.now.Add(o.duration)) {
				fmt.Fprintf(log, "done: %d points sent\n", s.Accepted.Load())
				return nil
			}
			if on := len(g.Active(sim)) > 0; on != announced {
				announced = on
				state := "ends"
				if on {
					state = "starts"
				}
				fmt.Fprintf(log, "%s  incident %s %s\n", sim.Format("15:04"), o.scenario.Name, state)
			}
			if err := s.Send(ctx, g.Points(sim)); err != nil {
				return err
			}
			sim = sim.Add(time.Minute)
		}
	}
}

func waitReady(ctx context.Context, c *http.Client, target string, log io.Writer) error {
	for i := 0; ; i++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target+"/readyz", nil)
		resp, err := c.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if i == 0 {
			fmt.Fprintf(log, "waiting for %s…\n", target)
		}
		if !sleep(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
	}
}

func secs(v float64) string {
	if v != v { // NaN
		return "—"
	}
	return time.Duration(v * float64(time.Second)).Round(10 * time.Microsecond).String()
}

func printReport(w io.Writer, o LoadOptions, r LoadReport) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "points sent\t%d\n", r.Sent)
	fmt.Fprintf(tw, "accepted\t%d (%.1f%%)\n", r.Accepted, 100*float64(r.Accepted)/float64(max(r.Sent, 1)))
	fmt.Fprintf(tw, "dropped (backpressure)\t%d\n", r.Dropped)
	fmt.Fprintf(tw, "requests / failures\t%d / %d\n", r.Requests, r.Failures)
	fmt.Fprintf(tw, "throughput\t%.0f points/s (target %d)\n", r.Throughput(), o.Rate)
	fmt.Fprintf(tw, "buckets detected\t%d (bucket %s, %d metrics)\n", r.Buckets, r.Bucket, o.Metrics)
	fmt.Fprintf(tw, "detection latency p50\t%s\n", r.P50.Round(10*time.Microsecond))
	fmt.Fprintf(tw, "detection latency p90\t%s\n", r.P90.Round(10*time.Microsecond))
	fmt.Fprintf(tw, "detection latency p99\t%s\n", r.P99.Round(10*time.Microsecond))
	fmt.Fprintf(tw, "detection latency max\t%s\n", r.Max.Round(10*time.Microsecond))
	if r.ServerIngested > 0 {
		fmt.Fprintf(tw, "server: points ingested\t%.0f\n", r.ServerIngested)
		fmt.Fprintf(tw, "server: newest point → bucket detected p50 / p99\t%s / %s (includes the %s lateness wait)\n",
			secs(r.ServerP50), secs(r.ServerP99), o.Lateness)
	}
	tw.Flush()
}
