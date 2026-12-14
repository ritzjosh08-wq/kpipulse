package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func env(kv ...string) func(string) (string, bool) {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestApplyEnv(t *testing.T) {
	tests := []struct {
		name    string
		lookup  func(string) (string, bool)
		check   func(*testing.T, Config)
		wantErr []string
	}{
		{"nothing set keeps defaults", env(), func(t *testing.T, c Config) {
			if c.Addr != ":8080" || c.Demo.Enabled || c.Public.Enabled {
				t.Errorf("got addr %q demo %v public %v", c.Addr, c.Demo.Enabled, c.Public.Enabled)
			}
		}, nil},
		{"PORT binds all interfaces", env("PORT", "10000"), func(t *testing.T, c Config) {
			if c.Addr != "0.0.0.0:10000" {
				t.Errorf("addr = %q", c.Addr)
			}
		}, nil},
		{"KPIPULSE_ADDR beats PORT", env("PORT", "10000", "KPIPULSE_ADDR", "127.0.0.1:9000"), func(t *testing.T, c Config) {
			if c.Addr != "127.0.0.1:9000" {
				t.Errorf("addr = %q", c.Addr)
			}
		}, nil},
		{"typed values", env("KPIPULSE_DEMO", "true", "KPIPULSE_PUBLIC_MODE", "1", "KPIPULSE_DEMO_SPEED", "60",
			"KPIPULSE_BUCKET", "5m", "KPIPULSE_SHARDS", "3", "KPIPULSE_CORS_ORIGINS", "https://a.example, https://b.example",
			"KPIPULSE_LLM_MAX_CALLS_PER_HOUR", "5", "KPIPULSE_TRIGGER_COOLDOWN", "90s"), func(t *testing.T, c Config) {
			if !c.Demo.Enabled || !c.Public.Enabled || c.Demo.Speed != 60 || c.Bucket.D() != 5*time.Minute || c.Shards != 3 {
				t.Errorf("got %+v %+v bucket %s shards %d", c.Demo, c.Public, c.Bucket.D(), c.Shards)
			}
			if len(c.Server.CORSOrigins) != 2 || c.Server.CORSOrigins[1] != "https://b.example" {
				t.Errorf("cors = %q", c.Server.CORSOrigins)
			}
			if c.LLM.MaxCallsPerHour != 5 || c.Public.TriggerCooldown.D() != 90*time.Second {
				t.Errorf("llm %+v cooldown %s", c.LLM, c.Public.TriggerCooldown.D())
			}
		}, nil},
		{"public URL from Render", env("RENDER_EXTERNAL_URL", "https://kpipulse.onrender.com/"), func(t *testing.T, c Config) {
			if c.Server.PublicURL != "https://kpipulse.onrender.com" {
				t.Errorf("public url %q", c.Server.PublicURL)
			}
		}, nil},
		{"public URL from Fly", env("FLY_APP_NAME", "kpipulse-demo"), func(t *testing.T, c Config) {
			if c.Server.PublicURL != "https://kpipulse-demo.fly.dev" {
				t.Errorf("public url %q", c.Server.PublicURL)
			}
		}, nil},
		{"explicit public URL wins", env("KPIPULSE_PUBLIC_URL", "https://kpi.example/", "RENDER_EXTERNAL_URL", "https://x.onrender.com"), func(t *testing.T, c Config) {
			if c.Server.PublicURL != "https://kpi.example" {
				t.Errorf("public url %q", c.Server.PublicURL)
			}
		}, nil},
		{"llm settings", env("KPIPULSE_LLM_MODEL", "claude-sonnet-5-5", "KPIPULSE_LLM_EFFORT", "medium", "KPIPULSE_LLM_BASE_URL", "http://proxy:8080"), func(t *testing.T, c Config) {
			if c.LLM.Model != "claude-sonnet-5-5" || c.LLM.Effort != "medium" || c.LLM.BaseURL != "http://proxy:8080" {
				t.Errorf("llm %+v", c.LLM)
			}
		}, nil},
		{"every bad value is reported", env("PORT", "http", "KPIPULSE_DEMO", "maybe", "KPIPULSE_SHARDS", "four", "KPIPULSE_BUCKET", "soon", "KPIPULSE_RATE_LIMIT", "fast"),
			nil, []string{"PORT", "KPIPULSE_DEMO", "KPIPULSE_SHARDS", "KPIPULSE_BUCKET", "KPIPULSE_RATE_LIMIT"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Default()
			err := ApplyEnv(&c, tt.lookup)
			for _, w := range tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Errorf("error %v does not mention %q", err, w)
				}
			}
			if tt.wantErr == nil && err != nil {
				t.Fatal(err)
			}
			if tt.check != nil {
				tt.check(t, c)
			}
		})
	}
}

func TestApplyPublic(t *testing.T) {
	tests := []struct {
		name   string
		public bool
		want   func(Config) bool
	}{
		{"off changes nothing", false, func(c Config) bool { return c.Server.RateLimit == 100 && c.MaxIncidents == 500 }},
		{"on tightens limits", true, func(c Config) bool {
			return c.Server.RateLimit == 20 && c.Server.Burst == 60 && c.MaxIncidents == 100 &&
				c.Server.MaxStreamClients == 100 && c.RetentionDays == 1 && !c.Server.Pprof
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Default()
			c.Server.Pprof = true
			if !tt.public {
				c.Server.Pprof = false
			}
			c.Public.Enabled = tt.public
			c.ApplyPublic()
			if !tt.want(c) {
				t.Errorf("unexpected config: server %+v incidents %d retention %d", c.Server, c.MaxIncidents, c.RetentionDays)
			}
			if err := c.Validate(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestRedacted(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		secrets []string
		keeps   []string
	}{
		{"token", func(c *Config) { c.Server.AuthToken = "s3cret-token" }, []string{"s3cret-token"}, []string{`"auth_token":"[redacted]"`}},
		{"no token stays empty", func(*Config) {}, nil, []string{`"auth_token":""`}},
		{"webhook path", func(c *Config) {
			c.Alerts.Webhooks = []Webhook{{Name: "slack", URL: "https://hooks.slack.com/services/T0/B0/XYZSECRET"}}
		}, []string{"XYZSECRET", "T0/B0"}, []string{"https://hooks.slack.com/[redacted]"}},
		{"unparseable webhook", func(c *Config) { c.Alerts.Webhooks = []Webhook{{URL: "::not a url"}} }, []string{"not a url"}, []string{`"url":"[redacted]"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Default()
			tt.mutate(&c)
			out := string(c.Redacted())
			if !json.Valid([]byte(out)) {
				t.Fatalf("not JSON: %s", out)
			}
			for _, s := range tt.secrets {
				if strings.Contains(out, s) {
					t.Errorf("secret %q leaked: %s", s, out)
				}
			}
			for _, k := range tt.keeps {
				if !strings.Contains(out, k) {
					t.Errorf("missing %q in %s", k, out)
				}
			}
		})
	}
	c := Default()
	c.Server.AuthToken = "x"
	_ = c.Redacted()
	if c.Server.AuthToken != "x" {
		t.Error("Redacted modified the receiver")
	}
}
