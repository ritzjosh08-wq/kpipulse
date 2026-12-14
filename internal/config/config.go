// Package config loads and validates KPI Pulse configuration. Sources are
// layered, later ones winning: defaults, a JSON file, KPIPULSE_*
// environment variables (see ApplyEnv), then command-line flags. Every
// problem is reported at once, with the JSON path of the offending field.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"runtime"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Detector names understood by the detector suite.
const (
	DetectorEWMA     = "ewma"
	DetectorRobustZ  = "robust_z"
	DetectorSeasonal = "seasonal"
	DetectorCUSUM    = "cusum"
)

// KnownDetectors lists every valid detector name.
var KnownDetectors = []string{DetectorEWMA, DetectorRobustZ, DetectorSeasonal, DetectorCUSUM}

// Config is the whole configuration.
type Config struct {
	Addr          string         `json:"addr"`
	DataDir       string         `json:"data_dir"` // empty: no persistence
	Bucket        model.Duration `json:"bucket"`   // 1m, 5m or 1h
	Lateness      model.Duration `json:"lateness"` // out-of-order tolerance
	Shards        int            `json:"shards"`   // detector workers
	QueueSize     int            `json:"queue_size"`
	RetentionDays int            `json:"retention_days"`
	SnapshotEvery model.Duration `json:"snapshot_every"`
	History       int            `json:"history"`       // buckets kept in memory per metric
	MaxIncidents  int            `json:"max_incidents"` // incidents kept; the oldest resolved are dropped beyond it

	Detectors DetectorConfig  `json:"detectors"`
	RootCause RootCauseConfig `json:"root_cause"`
	Alerts    AlertConfig     `json:"alerts"`
	Server    ServerConfig    `json:"server"`
	Demo      DemoConfig      `json:"demo"`
	Public    PublicConfig    `json:"public"`
	LLM       LLMConfig       `json:"llm"`
	Metrics   []MetricConfig  `json:"metrics"`
}

// DemoConfig controls the built-in synthetic shop (internal/demo).
type DemoConfig struct {
	Enabled bool    `json:"enabled"` // start the generator at boot
	Speed   float64 `json:"speed"`   // simulated minutes per real minute
}

// PublicConfig hardens a hosted, anonymous demo. When Enabled, data can
// only come from the demo generator (POST /api/ingest and stopping the
// demo are refused), triggering incidents is throttled per client and
// globally, the API rate limit is RateLimit/Burst instead of the server's,
// and the UI shows a "public demo" banner.
type PublicConfig struct {
	Enabled         bool           `json:"enabled"`
	TriggerCooldown model.Duration `json:"trigger_cooldown"` // per client between incident triggers
	TriggerPerHour  int            `json:"trigger_per_hour"` // global cap on incident triggers
	RateLimit       float64        `json:"rate_limit"`       // API requests/s per client
	Burst           int            `json:"burst"`
}

// LLMConfig configures AI incident summaries (internal/summarize). The
// API key is never part of the config: it is read from ANTHROPIC_API_KEY.
type LLMConfig struct {
	Model           string         `json:"model"`
	Effort          string         `json:"effort"`             // output_config.effort: low, medium, high, xhigh, max
	MaxCallsPerHour int            `json:"max_calls_per_hour"` // global budget; 0 is unlimited
	Workers         int            `json:"workers"`            // concurrent summary requests
	Timeout         model.Duration `json:"timeout"`            // per attempt; 429/5xx are retried twice
	// BaseURL overrides https://api.anthropic.com, e.g. for an egress proxy.
	BaseURL string `json:"base_url,omitempty"`
}

// DetectorConfig tunes the detector suite.
type DetectorConfig struct {
	Default   []string           `json:"default"`   // detectors for metrics that do not choose
	Weights   map[string]float64 `json:"weights"`   // ensemble vote weights
	Quorum    float64            `json:"quorum"`    // share of warm weight that must agree, (0,1]
	MinVotes  int                `json:"min_votes"` // detectors that must agree (capped at the number warm)
	Threshold float64            `json:"threshold"` // |score| that makes a detector vote
	Warmup    int                `json:"warmup"`    // buckets before a detector may vote
	EWMA      struct {
		Alpha float64 `json:"alpha"`
	} `json:"ewma"`
	RobustZ struct {
		Window int `json:"window"`
	} `json:"robust_z"`
	Seasonal struct {
		Alpha float64 `json:"alpha"` // learning rate of the slot profile
		Trend int     `json:"trend"` // moving-average length for the trend, in buckets
	} `json:"seasonal"`
	CUSUM struct {
		K float64 `json:"k"` // slack, in standard deviations
		H float64 `json:"h"` // decision interval, in standard deviations
	} `json:"cusum"`
}

// RootCauseConfig tunes the root-cause engine.
type RootCauseConfig struct {
	MaxDepth    int `json:"max_depth"`    // drill-down levels
	MaxSegments int `json:"max_segments"` // per dimension in a report
	MaxLag      int `json:"max_lag"`      // cross-correlation lags, in buckets
	Window      int `json:"window"`       // buckets of history for correlation
	Baseline    int `json:"baseline"`     // normal buckets averaged for segment shares
}

// AlertRule decides when an anomaly becomes a notification.
type AlertRule struct {
	Name        string         `json:"name"`
	Metric      string         `json:"metric"`       // glob, "*" for all
	MinSeverity model.Severity `json:"min_severity"` // default info
	For         int            `json:"for"`          // consecutive anomalous buckets required
	Cooldown    model.Duration `json:"cooldown"`     // minimum time between notifications
}

// Webhook is a generic JSON webhook sink.
type Webhook struct {
	Name       string `json:"name"`
	URL        string `json:"url"`
	MaxRetries int    `json:"max_retries"`
	// Format is "json" (default: the notification as JSON) or "slack"
	// (Block Kit message for a Slack incoming webhook).
	Format string `json:"format"`
}

// AlertConfig configures alerting.
type AlertConfig struct {
	Rules        []AlertRule `json:"rules"`
	Webhooks     []Webhook   `json:"webhooks"`
	ResolveAfter int         `json:"resolve_after"` // quiet buckets before an incident resolves
}

// ServerConfig configures the HTTP server.
type ServerConfig struct {
	AuthToken   string   `json:"auth_token"`   // bearer token; empty disables auth
	RateLimit   float64  `json:"rate_limit"`   // requests/s per client; 0 = unlimited
	Burst       int      `json:"burst"`        // token bucket size
	CORSOrigins []string `json:"cors_origins"` // allowed origins, "*" for dev
	Pprof       bool     `json:"pprof"`        // mount /debug/pprof
	// MaxStreamClients caps concurrent /api/stream connections; extra
	// clients get 503 with Retry-After. 0 means unlimited.
	MaxStreamClients int `json:"max_stream_clients"`
	// TrustProxy takes the client IP for rate limits from the proxy's
	// headers (Fly-Client-IP, CF-Connecting-IP, else the last
	// X-Forwarded-For hop) instead of the TCP peer. Enable it only behind a
	// proxy that sets them, such as Render or Fly.io.
	TrustProxy bool `json:"trust_proxy"`
	// PublicURL is the dashboard's external base URL, used for links in
	// alerts, e.g. https://kpipulse.onrender.com.
	PublicURL string `json:"public_url"`
}

// MetricConfig describes one metric.
type MetricConfig struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Unit        string   `json:"unit"`
	Agg         string   `json:"agg"`        // sum (default), avg, min, max, count
	Detectors   []string `json:"detectors"`  // overrides detectors.default
	Related     []string `json:"related"`    // metrics to correlate in root cause
	Dimensions  []string `json:"dimensions"` // drill-down dimensions; empty: all seen
	// Better says which direction is good news: "up" (revenue), "down"
	// (errors, latency) or "" (neither). The dashboard colours deltas by it.
	Better string `json:"better,omitempty"`
}

// Aggregations supported by the bucketer.
var aggs = map[string]bool{"sum": true, "avg": true, "min": true, "max": true, "count": true}

// Default returns a working configuration for the bundled demo metrics.
func Default() Config {
	c := Config{
		Addr: ":8080", Bucket: model.Duration(time.Minute), Lateness: model.Duration(2 * time.Minute),
		Shards: runtime.GOMAXPROCS(0), QueueSize: 65536, RetentionDays: 7,
		SnapshotEvery: model.Duration(time.Minute), History: 2880, MaxIncidents: 500,
	}
	c.Detectors.Default = []string{DetectorEWMA, DetectorRobustZ, DetectorSeasonal, DetectorCUSUM}
	c.Detectors.Weights = map[string]float64{DetectorEWMA: 1, DetectorRobustZ: 1, DetectorSeasonal: 1.5, DetectorCUSUM: 0.75}
	c.Detectors.Quorum = 0.45
	c.Detectors.MinVotes = 2
	c.Detectors.Threshold = 4
	c.Detectors.Warmup = 60 // one hour of 1m buckets: variance estimates settle before anyone votes
	c.Detectors.EWMA.Alpha = 0.1
	c.Detectors.RobustZ.Window = 120
	c.Detectors.Seasonal.Alpha = 0.2
	c.Detectors.Seasonal.Trend = 60
	c.Detectors.CUSUM.K = 0.5
	c.Detectors.CUSUM.H = 8
	c.RootCause = RootCauseConfig{MaxDepth: 2, MaxSegments: 5, MaxLag: 10, Window: 60, Baseline: 30}
	c.Alerts.ResolveAfter = 5
	c.Alerts.Rules = []AlertRule{{Name: "default", Metric: "*", MinSeverity: model.SeverityWarning, For: 2, Cooldown: model.Duration(10 * time.Minute)}}
	c.Server = ServerConfig{RateLimit: 100, Burst: 200, MaxStreamClients: 200}
	c.Demo = DemoConfig{Speed: 30}
	c.Public = PublicConfig{TriggerCooldown: model.Duration(time.Minute), TriggerPerHour: 30, RateLimit: 20, Burst: 60}
	c.LLM = LLMConfig{Model: "claude-opus-5-5", Effort: "low", MaxCallsPerHour: 30, Workers: 2, Timeout: model.Duration(15 * time.Second)}
	// The default KPIs are those of the built-in demo shop (internal/demo);
	// each lists the others as related so root cause can correlate them.
	related := []string{"revenue", "orders", "conversion_rate", "signups", "checkout_errors", "p95_latency_ms"}
	c.Metrics = []MetricConfig{
		{Name: "revenue", Description: "Gross revenue", Unit: "$", Agg: "sum", Related: related, Better: "up"},
		{Name: "orders", Description: "Completed orders", Agg: "sum", Related: related, Better: "up"},
		{Name: "conversion_rate", Description: "Sessions that convert", Unit: "%", Agg: "avg", Related: related, Better: "up"},
		{Name: "signups", Description: "New accounts", Agg: "sum", Related: related, Better: "up"},
		{Name: "checkout_errors", Description: "Failed checkout attempts", Agg: "sum", Related: related, Better: "down"},
		{Name: "p95_latency_ms", Description: "p95 checkout latency", Unit: "ms", Agg: "avg", Related: related, Better: "down"},
	}
	return c
}

// Load reads a JSON config file over the defaults. Unknown fields are
// rejected so typos fail fast. An empty path returns Default().
func Load(file string) (Config, error) {
	c := Default()
	if file == "" {
		return c, c.Validate()
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return c, fmt.Errorf("read config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("parse config %s: %w", file, err)
	}
	if err := c.Validate(); err != nil {
		return c, fmt.Errorf("config %s: %w", file, err)
	}
	return c, nil
}

// Metric returns the configuration for name, or a default sum metric.
func (c *Config) Metric(name string) MetricConfig {
	for _, m := range c.Metrics {
		if m.Name == name {
			return m
		}
	}
	return MetricConfig{Name: name, Agg: "sum"}
}

// DetectorsFor returns the detector names for a metric.
func (c *Config) DetectorsFor(name string) []string {
	if m := c.Metric(name); len(m.Detectors) > 0 {
		return m.Detectors
	}
	return c.Detectors.Default
}

// Validate checks every field and returns all problems joined.
func (c *Config) Validate() error {
	var errs []error
	bad := func(field, format string, a ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", field, fmt.Sprintf(format, a...)))
	}
	switch c.Bucket.D() {
	case time.Second, 10 * time.Second, time.Minute, 5 * time.Minute, time.Hour:
	default:
		bad("bucket", "must be 1s, 10s, 1m, 5m or 1h, got %s", c.Bucket.D())
	}
	if c.Lateness < 0 {
		bad("lateness", "must not be negative")
	}
	if c.Shards < 1 || c.Shards > 1024 {
		bad("shards", "must be 1..1024, got %d", c.Shards)
	}
	if c.QueueSize < 1 {
		bad("queue_size", "must be positive")
	}
	if c.RetentionDays < 0 {
		bad("retention_days", "must not be negative")
	}
	if c.History < 10 {
		bad("history", "must be at least 10 buckets")
	}
	if c.DataDir != "" && c.SnapshotEvery.D() < time.Second {
		bad("snapshot_every", "must be at least 1s when data_dir is set")
	}
	d := c.Detectors
	if len(d.Default) == 0 {
		bad("detectors.default", "needs at least one detector")
	}
	checkNames := func(field string, names []string) {
		for _, n := range names {
			if !known(n) {
				bad(field, "unknown detector %q (want one of %v)", n, KnownDetectors)
			}
		}
	}
	checkNames("detectors.default", d.Default)
	for n, w := range d.Weights {
		if !known(n) {
			bad("detectors.weights", "unknown detector %q", n)
		} else if w < 0 {
			bad("detectors.weights."+n, "must not be negative")
		}
	}
	if d.Quorum <= 0 || d.Quorum > 1 {
		bad("detectors.quorum", "must be in (0, 1], got %g", d.Quorum)
	}
	if d.MinVotes < 1 {
		bad("detectors.min_votes", "must be at least 1")
	}
	if d.Threshold <= 0 {
		bad("detectors.threshold", "must be positive")
	}
	if d.Warmup < 2 {
		bad("detectors.warmup", "must be at least 2")
	}
	if d.EWMA.Alpha <= 0 || d.EWMA.Alpha >= 1 {
		bad("detectors.ewma.alpha", "must be in (0, 1)")
	}
	if d.RobustZ.Window < 5 {
		bad("detectors.robust_z.window", "must be at least 5")
	}
	if d.Seasonal.Alpha <= 0 || d.Seasonal.Alpha >= 1 {
		bad("detectors.seasonal.alpha", "must be in (0, 1)")
	}
	if d.Seasonal.Trend < 2 {
		bad("detectors.seasonal.trend", "must be at least 2")
	}
	if d.CUSUM.K < 0 || d.CUSUM.H <= 0 {
		bad("detectors.cusum", "need k >= 0 and h > 0")
	}
	rc := c.RootCause
	if rc.MaxDepth < 1 || rc.MaxDepth > 5 {
		bad("root_cause.max_depth", "must be 1..5")
	}
	if rc.MaxSegments < 1 {
		bad("root_cause.max_segments", "must be positive")
	}
	if rc.MaxLag < 0 || rc.Window < 10 || rc.MaxLag >= rc.Window/2 {
		bad("root_cause", "need window >= 10 and 0 <= max_lag < window/2")
	}
	if rc.Baseline < 1 {
		bad("root_cause.baseline", "must be positive")
	}
	for i, r := range c.Alerts.Rules {
		f := fmt.Sprintf("alerts.rules[%d]", i)
		if _, err := path.Match(r.Metric, "x"); r.Metric == "" || err != nil {
			bad(f+".metric", "must be a metric name or glob")
		}
		if r.For < 1 {
			c.Alerts.Rules[i].For = 1
		}
		if r.MinSeverity == 0 {
			c.Alerts.Rules[i].MinSeverity = model.SeverityInfo
		}
		if r.Cooldown < 0 {
			bad(f+".cooldown", "must not be negative")
		}
	}
	for i, w := range c.Alerts.Webhooks {
		if w.URL == "" {
			bad(fmt.Sprintf("alerts.webhooks[%d].url", i), "is required")
		}
		if w.Format != "" && w.Format != "json" && w.Format != "slack" {
			bad(fmt.Sprintf("alerts.webhooks[%d].format", i), "want json or slack, got %q", w.Format)
		}
	}
	if c.Alerts.ResolveAfter < 1 {
		bad("alerts.resolve_after", "must be at least 1")
	}
	if u := c.Server.PublicURL; u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		bad("server.public_url", "must start with http:// or https://")
	}
	if c.Server.RateLimit < 0 {
		bad("server.rate_limit", "must not be negative")
	}
	if c.Server.MaxStreamClients < 0 {
		bad("server.max_stream_clients", "must not be negative")
	}
	if c.MaxIncidents < 1 {
		bad("max_incidents", "must be at least 1")
	}
	if c.Demo.Speed <= 0 {
		bad("demo.speed", "must be positive")
	}
	if p := c.Public; p.TriggerCooldown < 0 || p.TriggerPerHour < 0 || p.RateLimit < 0 || p.Burst < 0 {
		bad("public", "trigger_cooldown, trigger_per_hour, rate_limit and burst must not be negative")
	}
	switch c.LLM.Effort {
	case "low", "medium", "high", "xhigh", "max":
	default:
		bad("llm.effort", "want low, medium, high, xhigh or max, got %q", c.LLM.Effort)
	}
	if u := c.LLM.BaseURL; u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		bad("llm.base_url", "must start with http:// or https://")
	}
	if c.LLM.Model == "" {
		bad("llm.model", "is required")
	}
	if c.LLM.MaxCallsPerHour < 0 || c.LLM.Workers < 1 || c.LLM.Timeout.D() < time.Second {
		bad("llm", "need max_calls_per_hour >= 0, workers >= 1 and timeout >= 1s")
	}
	seen := map[string]bool{}
	for i, m := range c.Metrics {
		f := fmt.Sprintf("metrics[%d]", i)
		switch {
		case m.Name == "":
			bad(f+".name", "is required")
		case seen[m.Name]:
			bad(f+".name", "duplicate metric %q", m.Name)
		}
		seen[m.Name] = true
		if m.Agg == "" {
			c.Metrics[i].Agg = "sum"
		} else if !aggs[m.Agg] {
			bad(f+".agg", "unknown aggregation %q (want sum, avg, min, max or count)", m.Agg)
		}
		checkNames(f+".detectors", m.Detectors)
		if m.Better != "" && m.Better != "up" && m.Better != "down" {
			bad(f+".better", "want up, down or empty, got %q", m.Better)
		}
	}
	return errors.Join(errs...)
}

func known(n string) bool {
	for _, k := range KnownDetectors {
		if k == n {
			return true
		}
	}
	return false
}
