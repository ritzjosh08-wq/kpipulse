package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

func TestDefaultIsValid(t *testing.T) {
	c := Default()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := c.DetectorsFor("revenue"); len(got) != 4 {
		t.Errorf("DetectorsFor = %v", got)
	}
	if m := c.Metric("unknown"); m.Agg != "sum" {
		t.Errorf("unknown metric agg = %q", m.Agg)
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   []string // substrings that must all appear; nil = valid
	}{
		{"default", func(*Config) {}, nil},
		{"bad bucket", func(c *Config) { c.Bucket = model.Duration(7 * time.Minute) }, []string{"bucket"}},
		{"bad shards", func(c *Config) { c.Shards = 0 }, []string{"shards"}},
		{"unknown detector", func(c *Config) { c.Detectors.Default = []string{"prophet"} }, []string{`unknown detector "prophet"`}},
		{"bad quorum", func(c *Config) { c.Detectors.Quorum = 1.5 }, []string{"quorum"}},
		{"bad alpha", func(c *Config) { c.Detectors.EWMA.Alpha = 1 }, []string{"ewma.alpha"}},
		{"lag too big", func(c *Config) { c.RootCause.MaxLag = 40 }, []string{"max_lag"}},
		{"dup metric", func(c *Config) { c.Metrics = append(c.Metrics, MetricConfig{Name: "revenue"}) }, []string{"duplicate"}},
		{"bad agg", func(c *Config) { c.Metrics[0].Agg = "median" }, []string{"metrics[0].agg"}},
		{"webhook url", func(c *Config) { c.Alerts.Webhooks = []Webhook{{Name: "x"}} }, []string{"webhooks[0].url"}},
		{"webhook format", func(c *Config) { c.Alerts.Webhooks = []Webhook{{URL: "https://h.example", Format: "teams"}} }, []string{"webhooks[0].format"}},
		{"slack webhook ok", func(c *Config) { c.Alerts.Webhooks = []Webhook{{URL: "https://hooks.slack.com/x", Format: "slack"}} }, nil},
		{"public url scheme", func(c *Config) { c.Server.PublicURL = "kpi.example" }, []string{"server.public_url"}},
		{"llm base url scheme", func(c *Config) { c.LLM.BaseURL = "api.anthropic.com" }, []string{"llm.base_url"}},
		{"several at once", func(c *Config) { c.Shards = 0; c.QueueSize = 0 }, []string{"shards", "queue_size"}},
		{"bad glob", func(c *Config) { c.Alerts.Rules[0].Metric = "[" }, []string{"rules[0].metric"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Default()
			tt.mutate(&c)
			err := c.Validate()
			if tt.want == nil {
				if err != nil {
					t.Fatalf("unexpected %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q missing %q", err, w)
				}
			}
		})
	}
}

func TestValidateFillsDefaults(t *testing.T) {
	c := Default()
	c.Alerts.Rules = []AlertRule{{Metric: "rev*"}}
	c.Metrics = []MetricConfig{{Name: "x"}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if r := c.Alerts.Rules[0]; r.For != 1 || r.MinSeverity != model.SeverityInfo {
		t.Errorf("rule defaults = %+v", r)
	}
	if c.Metrics[0].Agg != "sum" {
		t.Errorf("agg default = %q", c.Metrics[0].Agg)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tests := []struct {
		name string
		file string
		sub  string // expected error substring; "" = ok
	}{
		{"empty path", "", ""},
		{"override", write("ok.json", `{"addr":":9090","bucket":"5m","detectors":{"quorum":0.6}}`), ""},
		{"typo", write("typo.json", `{"adress":":1"}`), "unknown field"},
		{"invalid", write("bad.json", `{"shards":-1}`), "shards"},
		{"syntax", write("syntax.json", `{`), "parse config"},
		{"missing", filepath.Join(dir, "nope.json"), "read config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Load(tt.file)
			if tt.sub == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.sub) {
				t.Fatalf("err = %v, want %q", err, tt.sub)
			}
			_ = c
		})
	}
	c, err := Load(filepath.Join(dir, "ok.json"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":9090" || c.Bucket.D() != 5*time.Minute || c.Detectors.Quorum != 0.6 || c.Detectors.Threshold != 4 {
		t.Errorf("merged config wrong: %+v", c)
	}
}
