package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// EnvPrefix starts every configuration environment variable.
const EnvPrefix = "KPIPULSE_"

// envVar is one supported environment variable and how it sets a field.
type envVar struct {
	name string
	help string
	set  func(c *Config, v string) error
}

// envVars lists the supported variables. PORT (set by Render, Fly.io,
// Heroku and others) is handled here too: it sets the listen address to
// 0.0.0.0:$PORT unless KPIPULSE_ADDR is also set.
var envVars = []envVar{
	{"ADDR", "listen address, e.g. :8080", func(c *Config, v string) error { c.Addr = v; return nil }},
	{"DATA_DIR", "directory for WAL and snapshots; empty keeps state in memory", func(c *Config, v string) error { c.DataDir = v; return nil }},
	{"BUCKET", "bucket width: 1s, 10s, 1m, 5m or 1h", durationVar(func(c *Config) *model.Duration { return &c.Bucket })},
	{"SHARDS", "detector workers", intVar(func(c *Config) *int { return &c.Shards })},
	{"HISTORY", "buckets kept in memory per metric", intVar(func(c *Config) *int { return &c.History })},
	{"RETENTION_DAYS", "days of WAL and incidents kept", intVar(func(c *Config) *int { return &c.RetentionDays })},
	{"MAX_INCIDENTS", "incidents kept in memory", intVar(func(c *Config) *int { return &c.MaxIncidents })},
	{"AUTH_TOKEN", "bearer token for /api and /metrics (secret)", func(c *Config, v string) error { c.Server.AuthToken = v; return nil }},
	{"RATE_LIMIT", "API requests/s per client", floatVar(func(c *Config) *float64 { return &c.Server.RateLimit })},
	{"BURST", "API rate-limit burst", intVar(func(c *Config) *int { return &c.Server.Burst })},
	{"CORS_ORIGINS", "comma-separated allowed origins", func(c *Config, v string) error { c.Server.CORSOrigins = splitList(v); return nil }},
	{"MAX_STREAM_CLIENTS", "concurrent SSE clients; 0 is unlimited", intVar(func(c *Config) *int { return &c.Server.MaxStreamClients })},
	{"PUBLIC_URL", "external base URL for links in alerts (default: Render's RENDER_EXTERNAL_URL)", func(c *Config, v string) error { c.Server.PublicURL = strings.TrimRight(v, "/"); return nil }},
	{"TRUST_PROXY", "take client IPs from proxy headers", boolVar(func(c *Config) *bool { return &c.Server.TrustProxy })},
	{"PPROF", "serve /debug/pprof", boolVar(func(c *Config) *bool { return &c.Server.Pprof })},
	{"DEMO", "start the built-in demo shop", boolVar(func(c *Config) *bool { return &c.Demo.Enabled })},
	{"DEMO_SPEED", "demo time compression", floatVar(func(c *Config) *float64 { return &c.Demo.Speed })},
	{"PUBLIC_MODE", "harden for an anonymous hosted demo", boolVar(func(c *Config) *bool { return &c.Public.Enabled })},
	{"TRIGGER_COOLDOWN", "public mode: per-client wait between incident triggers", durationVar(func(c *Config) *model.Duration { return &c.Public.TriggerCooldown })},
	{"TRIGGER_PER_HOUR", "public mode: global cap on incident triggers", intVar(func(c *Config) *int { return &c.Public.TriggerPerHour })},
	{"LLM_MODEL", "Claude model for incident summaries", func(c *Config, v string) error { c.LLM.Model = v; return nil }},
	{"LLM_EFFORT", "output_config.effort for summaries", func(c *Config, v string) error { c.LLM.Effort = v; return nil }},
	{"LLM_MAX_CALLS_PER_HOUR", "global budget of summary requests", intVar(func(c *Config) *int { return &c.LLM.MaxCallsPerHour })},
	{"LLM_WORKERS", "concurrent summary requests", intVar(func(c *Config) *int { return &c.LLM.Workers })},
	{"LLM_BASE_URL", "Claude API base URL (default https://api.anthropic.com)", func(c *Config, v string) error { c.LLM.BaseURL = v; return nil }},
	{"LLM_TIMEOUT", "Claude API timeout per attempt", durationVar(func(c *Config) *model.Duration { return &c.LLM.Timeout })},
}

// EnvNames returns the supported variable names with their help text,
// for -help output and docs.
func EnvNames() [][2]string {
	out := make([][2]string, 0, len(envVars)+1)
	for _, e := range envVars {
		out = append(out, [2]string{EnvPrefix + e.name, e.help})
	}
	return append(out, [2]string{"PORT", "listen on 0.0.0.0:$PORT (set by hosting platforms) unless KPIPULSE_ADDR is set"})
}

// ApplyEnv layers environment variables over c. lookup is os.LookupEnv in
// production. Every malformed value is reported, named by its variable.
func ApplyEnv(c *Config, lookup func(string) (string, bool)) error {
	var errs []error
	if port, ok := lookup("PORT"); ok && port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			errs = append(errs, fmt.Errorf("PORT: want 1..65535, got %q", port))
		} else {
			c.Addr = "0.0.0.0:" + port
		}
	}
	for _, e := range envVars {
		v, ok := lookup(EnvPrefix + e.name)
		if !ok {
			continue
		}
		if err := e.set(c, strings.TrimSpace(v)); err != nil {
			errs = append(errs, fmt.Errorf("%s%s: %w", EnvPrefix, e.name, err))
		}
	}
	// links in alerts: the platform's own URL when none is configured
	if c.Server.PublicURL == "" {
		if u, ok := lookup("RENDER_EXTERNAL_URL"); ok && u != "" {
			c.Server.PublicURL = strings.TrimRight(u, "/")
		} else if app, ok := lookup("FLY_APP_NAME"); ok && app != "" {
			c.Server.PublicURL = "https://" + app + ".fly.dev"
		}
	}
	return errors.Join(errs...)
}

func intVar(field func(*Config) *int) func(*Config, string) error {
	return func(c *Config, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("want an integer, got %q", v)
		}
		*field(c) = n
		return nil
	}
}

func floatVar(field func(*Config) *float64) func(*Config, string) error {
	return func(c *Config, v string) error {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return fmt.Errorf("want a number, got %q", v)
		}
		*field(c) = f
		return nil
	}
}

func boolVar(field func(*Config) *bool) func(*Config, string) error {
	return func(c *Config, v string) error {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("want true or false, got %q", v)
		}
		*field(c) = b
		return nil
	}
}

func durationVar(field func(*Config) *model.Duration) func(*Config, string) error {
	return func(c *Config, v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("want a duration such as 1m, got %q", v)
		}
		*field(c) = model.Duration(d)
		return nil
	}
}

func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ApplyPublic tightens limits for an anonymous hosted demo. It is called
// after every source is layered, so it sees the final Public.Enabled.
func (c *Config) ApplyPublic() {
	if !c.Public.Enabled {
		return
	}
	c.Server.RateLimit, c.Server.Burst = c.Public.RateLimit, c.Public.Burst
	if c.Server.MaxStreamClients == 0 || c.Server.MaxStreamClients > 100 {
		c.Server.MaxStreamClients = 100
	}
	c.MaxIncidents = min(c.MaxIncidents, 100)
	c.RetentionDays = 1
	c.Server.Pprof = false
}

// Redacted is the configuration as safe to log or serve: the auth token
// and webhook URL paths (Slack and similar URLs embed a secret) are
// replaced. It returns JSON so it can be logged as one attribute.
func (c Config) Redacted() json.RawMessage {
	if c.Server.AuthToken != "" {
		c.Server.AuthToken = "[redacted]"
	}
	hooks := make([]Webhook, len(c.Alerts.Webhooks))
	for i, w := range c.Alerts.Webhooks {
		w.URL = redactURL(w.URL)
		hooks[i] = w
	}
	c.Alerts.Webhooks = hooks
	c.Metrics = nil // long and not secret; counted separately at start-up
	b, err := json.Marshal(c)
	if err != nil {
		return json.RawMessage(`{"error":"unencodable"}`)
	}
	return b
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "[redacted]"
	}
	return u.Scheme + "://" + u.Host + "/[redacted]"
}
