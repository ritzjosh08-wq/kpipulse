package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/api"
	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/demo"
	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/ingest"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/rootcause"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
	"github.com/ritzjosh08-wq/kpipulse/web"
)

// App wires the pipeline, detectors, root cause, alerting, storage and the
// HTTP server together:
//
//	sources -> ingest pipeline -> detect.Processor (per shard) -> sink
//	sink: store + WAL -> root cause (anomalies) -> alert manager -> dispatcher, SSE hub
type App struct {
	cfg    config.Config
	log    *slog.Logger
	now    func() time.Time
	Store  *store.Store
	Pipe   *ingest.Pipeline[detect.Result]
	Alerts *alert.Manager
	Disp   *alert.Dispatcher
	Hub    *api.Hub
	Server *api.Server
	Stats  *Stats
	Demo   *demo.Runner // built-in data generator, started by -demo or the UI
	Sums   *summarize.Service

	procs []*detect.Processor

	mu      sync.Mutex
	waiting map[string][]pending // by metric
}

// AppOptions are the knobs that are not part of the config file.
type AppOptions struct {
	Version string
	Logger  *slog.Logger
	Now     func() time.Time
	Pprof   http.Handler
	// Web overrides the embedded dashboard, e.g. os.DirFS("web") while
	// developing the UI so a browser reload picks up edits.
	Web fs.FS
	// DemoSpeed is the demo generator's time compression (default 30x).
	DemoSpeed float64
	// AnthropicKey enables AI incident summaries; empty: template only.
	AnthropicKey string
	// LLMBaseURL overrides the Claude API address (tests).
	LLMBaseURL string
}

func webFS(override fs.FS) fs.FS {
	if override != nil {
		return override
	}
	return web.FS()
}

// NewApp builds and recovers the application: it loads the newest
// snapshot, restores detector baselines and incidents, and replays the
// write-ahead log written after it.
func NewApp(cfg config.Config, o AppOptions) (*App, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	a := &App{cfg: cfg, log: o.Logger, now: o.Now, Hub: api.NewHub(1024), Stats: NewStats(), waiting: map[string][]pending{}}
	st, snap, err := store.Open(store.Options{Dir: cfg.DataDir, History: cfg.History, RetentionDays: cfg.RetentionDays, Logger: o.Logger})
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	a.Store = st
	for _, m := range cfg.Metrics {
		st.Describe(m.Name, m.Description, m.Unit, m.Agg)
	}

	sinks := []alert.Sink{
		alert.LogSink{Log: o.Logger},
		alert.FuncSink{SinkName: "feed", Fn: func(n alert.Notification) { a.publish("alert", n) }},
	}
	for _, wh := range cfg.Alerts.Webhooks {
		sinks = append(sinks, &alert.WebhookSink{SinkName: wh.Name, URL: wh.URL, MaxRetries: wh.MaxRetries, Format: wh.Format})
	}
	a.Disp = alert.NewDispatcher(sinks, 256, o.Logger)
	a.Sums = summarize.NewService(summarize.ServiceOptions{
		Summarizer: summarize.New(o.AnthropicKey, summarize.ClaudeConfig{
			Model: cfg.LLM.Model, Effort: cfg.LLM.Effort, MaxCallsPerHour: cfg.LLM.MaxCallsPerHour,
			Timeout: cfg.LLM.Timeout.D(), BaseURL: firstNonEmpty(o.LLMBaseURL, cfg.LLM.BaseURL), Metrics: summarize.NewMetrics(a.Stats.Reg),
		}, o.Logger),
		Workers: cfg.LLM.Workers, Logger: o.Logger, Now: o.Now,
		OnReady: func(id string, s summarize.Summary) {
			a.publish("summary", map[string]any{"incident_id": id, "summary": s})
		},
	})
	a.Alerts = alert.NewManager(cfg.Alerts, alert.Options{
		Step: cfg.Bucket.D(), Now: o.Now, MaxIncidents: cfg.MaxIncidents,
		Notify: func(n alert.Notification) {
			sum := a.Sums.Peek(summarize.FactsFrom(&n.Incident, cfg.Bucket.D()))
			n.Summary = &sum
			if cfg.Server.PublicURL != "" {
				n.Link = cfg.Server.PublicURL + "/incidents/" + n.Incident.ID
			}
			a.Disp.Send(n)
		},
		OnChange: func(kind string, in model.Incident) {
			if err := st.AppendIncident(in); err != nil {
				a.log.Error("wal: incident", "err", err)
			}
			// asks for an AI summary when the facts changed (rate-limited)
			sum, _ := a.Sums.Summary(summarize.FactsFrom(&in, cfg.Bucket.D()))
			a.publish("incident", map[string]any{"kind": kind, "incident": in, "summary": sum})
		},
	})

	a.Pipe = ingest.New(ingest.Options{
		Shards: cfg.Shards, QueueSize: cfg.QueueSize, Lateness: cfg.Lateness.D(), Logger: o.Logger,
	}, func(int) ingest.Processor[detect.Result] {
		p := detect.NewProcessor(cfg, o.Logger, o.Now)
		a.procs = append(a.procs, p)
		return p
	}, a.sink)

	if err := a.recover(snap); err != nil {
		return nil, err
	}
	a.Demo = demo.NewRunner(demo.RunnerOptions{
		Sink: a.Pipe, Speed: o.DemoSpeed, Now: o.Now, Logger: o.Logger,
		Last: func() time.Time {
			var last time.Time
			for _, m := range demo.Metrics {
				if info, ok := st.Info(m); ok && info.Points > 0 && info.Last.TS.After(last) {
					last = info.Last.TS
				}
			}
			return last
		},
		OnChange: func(s demo.Status) { a.publish("demo", s) },
	})
	a.bindMetrics(o.Version)
	a.Server = api.New(api.Options{
		Config: cfg, Store: st, Alerts: a.Alerts, Ingest: a.Pipe, Ready: a.Pipe.Ready, Hub: a.Hub,
		Metrics: a.metricsHandler(), Pprof: o.Pprof, Static: webFS(o.Web), Logger: o.Logger, Version: o.Version,
		Demo: a.Demo, Warming: a.Demo.WarmingUp, Summaries: a.Sums,
	})
	return a, nil
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }

func (a *App) shard(metric string) *detect.Processor {
	return a.procs[ingest.ShardFor(metric, len(a.procs))]
}

// recover restores state from the snapshot and the WAL.
func (a *App) recover(snap *store.Snapshot) error {
	start := time.Now()
	if snap != nil {
		byShard := make([]map[string]detect.MetricSnapshot, len(a.procs))
		for name, ms := range snap.Detectors {
			i := ingest.ShardFor(name, len(a.procs))
			if byShard[i] == nil {
				byShard[i] = map[string]detect.MetricSnapshot{}
			}
			byShard[i][name] = ms
		}
		for i, states := range byShard {
			if err := a.procs[i].Import(states); err != nil {
				return fmt.Errorf("restore detectors: %w", err)
			}
		}
		a.Alerts.Restore(snap.Incidents)
	}
	replayed := 0
	rs, err := a.Store.Recover(func(metric string, p model.SeriesPoint) {
		if a.shard(metric).Replay(metric, p.TS, float64(p.Value)) {
			replayed++
		}
	}, a.Alerts.Restore)
	if err != nil {
		return fmt.Errorf("recover: %w", err)
	}
	if snap != nil || rs.Records > 0 {
		a.log.Info("recovered state", "snapshot_seq", snapSeq(snap), "wal_records", rs.Records, "buckets_replayed", replayed,
			"truncated_bytes", rs.Truncated, "incidents", len(a.Alerts.List("", 0)), "took", time.Since(start).Round(time.Millisecond))
	}
	return nil
}

func snapSeq(s *store.Snapshot) uint64 {
	if s == nil {
		return 0
	}
	return s.Seq
}

func (a *App) publish(event string, v any) {
	if err := a.Hub.PublishJSON(event, v); err != nil {
		a.log.Error("publish", "event", event, "err", err)
	}
}

// pointEvent is the SSE payload of a closed bucket.
type pointEvent struct {
	Metric string            `json:"metric"`
	Point  model.SeriesPoint `json:"point"`
}

// MaxWait bounds how long an anomaly waits for related metrics to reach
// its bucket before it is analysed with what is there.
const MaxWait = 2 * time.Second

// pending is a result held back until related metrics catch up.
type pending struct {
	r     detect.Result
	since time.Time
}

// sink runs on the pipeline's single sink goroutine for every closed
// bucket of every metric. Points are stored and streamed at once.
// Anomalies need the same bucket of related metrics for correlation, but
// those are processed by other shards and may not have arrived yet, so an
// anomalous result waits in its metric's queue (and so does everything
// after it for that metric, keeping the alert manager's view in order)
// until they catch up or MaxWait passes.
func (a *App) sink(r detect.Result) {
	if r.Latency > 0 {
		a.Stats.Latency.ObserveDuration(r.Latency)
	}
	if err := a.Store.AppendPoint(r.Metric, r.Point); err != nil {
		a.log.Error("wal: point", "metric", r.Metric, "err", err)
	}
	a.publish("point", pointEvent{r.Metric, r.Point})

	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Anomaly != nil || len(a.waiting[r.Metric]) > 0 {
		a.waiting[r.Metric] = append(a.waiting[r.Metric], pending{r, a.now()})
	} else {
		a.evaluate(r)
	}
	a.drain(false)
}

// drain evaluates queued results whose related metrics have caught up (or
// all of them when force is set). Callers hold a.mu.
func (a *App) drain(force bool) {
	now := a.now()
	for metric, q := range a.waiting {
		i := 0
		for ; i < len(q); i++ {
			if !force && !a.caughtUp(q[i].r) && now.Sub(q[i].since) < MaxWait {
				break
			}
			a.evaluate(q[i].r)
		}
		if i == len(q) {
			delete(a.waiting, metric)
		} else {
			a.waiting[metric] = q[i:]
		}
	}
}

// caughtUp reports whether every related metric with data has a closed
// bucket at or after r's.
func (a *App) caughtUp(r detect.Result) bool {
	if r.Anomaly == nil {
		return true
	}
	for _, rel := range a.cfg.Metric(r.Metric).Related {
		if info, ok := a.Store.Info(rel); ok && info.Points > 0 && info.Last.TS.Before(r.Point.TS) {
			return false
		}
	}
	return true
}

// evaluate runs root cause and alerting for one result. Callers hold a.mu.
func (a *App) evaluate(r detect.Result) {
	if r.Anomaly == nil {
		a.Alerts.Observe(r.Metric, r.Point.TS, nil, nil)
		return
	}
	if a.Demo != nil && a.Demo.Backfilled(r.Point.TS) {
		// the demo's generated history: detectors are still warming up on
		// it, so its anomalies would only be noise in the incident list
		a.Alerts.Observe(r.Metric, r.Point.TS, nil, nil)
		return
	}
	a.Stats.CountAnomaly(r.Anomaly)
	rc := a.rootCause(r)
	window.Release(r.Bucket)
	a.Alerts.Observe(r.Metric, r.Point.TS, r.Anomaly, rc) // assigns the anomaly and incident IDs
	if err := a.Store.AppendAnomaly(*r.Anomaly); err != nil {
		a.log.Error("wal: anomaly", "err", err)
	}
	a.publish("anomaly", r.Anomaly)
}

// flushWaiting evaluates held results whose wait expired; it runs on a
// timer so that a quiet stream does not strand them.
func (a *App) flushWaiting(force bool) {
	a.mu.Lock()
	a.drain(force)
	a.mu.Unlock()
}

// rootCause explains an anomalous bucket using its segments and the
// recent history of the metric and its related metrics.
func (a *App) rootCause(r detect.Result) *model.RootCauseReport {
	mc := a.cfg.Metric(r.Metric)
	step := a.cfg.Bucket.D()
	n := a.cfg.RootCause.Window
	in := rootcause.Input{
		Metric: r.Metric, Unit: mc.Unit, TS: r.Point.TS, Step: step, Agg: r.Agg,
		Actual: r.Anomaly.Value, Expected: r.Anomaly.Expected,
		Baseline:  r.Baseline,
		Target:    a.Store.Residuals(r.Metric, r.Point.TS, step, n),
		Residuals: true,
	}
	if r.Bucket != nil {
		in.Segments = r.Bucket.Segs
	}
	for _, rel := range mc.Related {
		if rel != r.Metric {
			in.Related = append(in.Related, rootcause.History{Metric: rel, Values: a.Store.Residuals(rel, r.Point.TS, step, n)})
		}
	}
	rep := rootcause.Analyze(in, rootcause.Options{MaxDepth: a.cfg.RootCause.MaxDepth, MaxSegments: a.cfg.RootCause.MaxSegments, MaxLag: a.cfg.RootCause.MaxLag})
	return &rep
}

// checkpoint writes a snapshot. While the pipeline runs, processor state
// is read on the shard goroutines; after it has drained, directly.
func (a *App) checkpoint(ctx context.Context) error {
	_, err := a.Store.Checkpoint(ctx, func(ctx context.Context) (map[string]detect.MetricSnapshot, []model.Incident, error) {
		states := map[string]detect.MetricSnapshot{}
		collect := func(p *detect.Processor) {
			for k, v := range p.Export() {
				states[k] = v
			}
		}
		if a.Pipe.Ready() {
			var mu sync.Mutex
			err := a.Pipe.Each(ctx, func(_ int, p ingest.Processor[detect.Result]) {
				mu.Lock()
				collect(p.(*detect.Processor))
				mu.Unlock()
			})
			if err != nil && !errors.Is(err, ingest.ErrClosed) {
				return nil, nil, err
			}
			if errors.Is(err, ingest.ErrClosed) {
				<-a.Pipe.Done()
				for _, p := range a.procs {
					collect(p)
				}
			}
		} else {
			for _, p := range a.procs {
				collect(p)
			}
		}
		return states, a.Alerts.List("", 0), nil
	})
	return err
}

// RunOptions are the optional sources started with Run.
type RunOptions struct {
	Replay      string  // CSV file to replay
	ReplaySpeed float64 // 0: as fast as possible
	Stream      string  // tcp:// or http(s):// NDJSON source
	Demo        bool    // start the demo generator
	// Grace bounds the whole shutdown (default 10s, what platforms such as
	// Render and Fly.io wait after SIGTERM by default): half for in-flight
	// HTTP requests, the rest for draining, the final snapshot and
	// notifications.
	Grace time.Duration
}

// Run serves until ctx is cancelled, then shuts down in order: close SSE
// streams and the HTTP server, stop the demo and other sources, drain the
// pipeline workers, write a final snapshot, deliver queued notifications
// and flush and close the WAL.
func (a *App) Run(ctx context.Context, ln net.Listener, o RunOptions) error {
	if o.Grace <= 0 {
		o.Grace = 10 * time.Second
	}
	pipeCtx, stopPipe := context.WithCancel(context.Background())
	defer stopPipe()
	go a.Pipe.Run(pipeCtx)
	storeCtx, stopStore := context.WithCancel(context.Background())
	storeDone := make(chan struct{})
	go func() { a.Store.Run(storeCtx); close(storeDone) }()

	var bg sync.WaitGroup
	if a.Store.Durable() {
		bg.Add(1)
		go func() {
			defer bg.Done()
			t := time.NewTicker(a.cfg.SnapshotEvery.D())
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if err := a.checkpoint(ctx); err != nil && ctx.Err() == nil {
						a.log.Error("snapshot failed", "err", err)
					}
				}
			}
		}()
	}
	bg.Add(1)
	go func() {
		defer bg.Done()
		a.logMemory(ctx, time.Minute)
	}()
	bg.Add(1)
	go func() {
		defer bg.Done()
		t := time.NewTicker(MaxWait / 4)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.flushWaiting(false)
			}
		}
	}()
	if o.Replay != "" {
		bg.Add(1)
		go func() {
			defer bg.Done()
			st, err := ingest.Replay(ctx, o.Replay, o.ReplaySpeed, a.Pipe)
			if err != nil && ctx.Err() == nil {
				a.log.Error("replay failed", "file", o.Replay, "err", err)
				return
			}
			a.log.Info("replay finished", "file", o.Replay, "rows", st.Rows, "rejected", st.Rejected, "from", st.First, "to", st.Last)
		}()
	}
	if o.Stream != "" {
		bg.Add(1)
		go func() {
			defer bg.Done()
			if err := ingest.ReadStream(ctx, o.Stream, a.Pipe, ingest.StreamOptions{Logger: a.log}); err != nil {
				a.log.Error("stream source failed", "src", o.Stream, "err", err)
			}
		}()
	}

	a.log.Info("kpipulse listening", "addr", ln.Addr().String(), "shards", a.cfg.Shards, "bucket", a.cfg.Bucket.D().String(),
		"data_dir", a.cfg.DataDir, "metrics", len(a.cfg.Metrics))
	if o.Demo {
		a.Demo.Start()
	}
	serveErr := a.Server.Serve(ctx, ln, o.Grace/2)
	deadline := time.Now().Add(o.Grace / 2) // what is left for draining and delivery

	// Shutdown, in dependency order.
	a.Demo.Stop()
	bg.Wait()
	stopPipe()
	<-a.Pipe.Done()
	a.flushWaiting(true)
	if a.Store.Durable() {
		if err := a.checkpoint(context.Background()); err != nil {
			a.log.Error("final snapshot failed", "err", err)
		}
	}
	a.Sums.Close() // cancels AI calls in flight
	dctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if err := a.Disp.Close(dctx); err != nil {
		a.log.Warn("undelivered notifications at shutdown", "err", err)
	}
	stopStore()
	<-storeDone
	if err := a.Store.Close(); err != nil {
		return fmt.Errorf("close store: %w", err)
	}
	a.log.Info("shutdown complete")
	return serveErr
}

// logMemory logs heap use every interval at debug level, so a small free
// instance's memory can be watched in the platform's log viewer.
func (a *App) logMemory(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			a.log.Debug("memory", "heap_alloc_mb", m.HeapAlloc>>20, "heap_sys_mb", m.HeapSys>>20, "sys_mb", m.Sys>>20,
				"gc_runs", m.NumGC, "goroutines", runtime.NumGoroutine(), "stream_clients", a.Hub.Subscribers(),
				"incidents", len(a.Alerts.List("", 0)))
		}
	}
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
