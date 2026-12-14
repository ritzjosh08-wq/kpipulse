package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseFlags(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "c.json")
	if err := os.WriteFile(cfgFile, []byte(`{"addr":":7000","data_dir":"from-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		args     []string
		env      map[string]string
		wantAddr string
		wantData string
		errSub   string
	}{
		{"defaults", nil, nil, ":8080", "", ""},
		{"file", []string{"-config", cfgFile}, nil, ":7000", "from-file", ""},
		{"config file from env", nil, map[string]string{"KPIPULSE_CONFIG": cfgFile}, ":7000", "from-file", ""},
		{"env beats file", []string{"-config", cfgFile}, map[string]string{"KPIPULSE_DATA_DIR": "from-env", "PORT": "10000"}, "0.0.0.0:10000", "from-env", ""},
		{"flags beat env", []string{"-config", cfgFile, "-addr", ":9000", "-data-dir", "d"}, map[string]string{"KPIPULSE_DATA_DIR": "from-env", "PORT": "10000"}, ":9000", "d", ""},
		{"bad env", nil, map[string]string{"KPIPULSE_SHARDS": "many"}, "", "", "KPIPULSE_SHARDS"},
		{"missing file", []string{"-config", filepath.Join(dir, "none.json")}, nil, "", "", "read config"},
		{"bad flag", []string{"-nope"}, nil, "", "", "not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			lookup := func(k string) (string, bool) { v, ok := tt.env[k]; return v, ok }
			o, err := parseFlags(tt.args, &stderr, lookup)
			if tt.errSub != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errSub) {
					t.Fatalf("err = %v, want %q", err, tt.errSub)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if o.cfg.Addr != tt.wantAddr || o.cfg.DataDir != tt.wantData {
				t.Errorf("addr=%q data=%q", o.cfg.Addr, o.cfg.DataDir)
			}
		})
	}
}

func TestParseFlagsDemoAndPublic(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		demo, publ bool
		rate       float64
	}{
		{"off by default", nil, nil, false, false, 100},
		{"env turns both on", nil, map[string]string{"KPIPULSE_DEMO": "true", "KPIPULSE_PUBLIC_MODE": "true"}, true, true, 20},
		{"flag beats env", []string{"-demo=false"}, map[string]string{"KPIPULSE_DEMO": "true"}, false, false, 100},
		{"flags", []string{"-demo", "-public"}, nil, true, true, 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, err := parseFlags(tt.args, &bytes.Buffer{}, func(k string) (string, bool) { v, ok := tt.env[k]; return v, ok })
			if err != nil {
				t.Fatal(err)
			}
			if o.cfg.Demo.Enabled != tt.demo || o.cfg.Public.Enabled != tt.publ || o.cfg.Server.RateLimit != tt.rate {
				t.Errorf("demo=%v public=%v rate=%v", o.cfg.Demo.Enabled, o.cfg.Public.Enabled, o.cfg.Server.RateLimit)
			}
		})
	}
}

func TestRunCheck(t *testing.T) {
	var out, errb bytes.Buffer
	if err := run(context.Background(), []string{"-check"}, &out, &errb); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "config ok: 6 metrics") {
		t.Errorf("output %q", out.String())
	}
}

func TestHealthcheck(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
		}
	}))
	defer ok.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer down.Close()
	tests := []struct {
		name    string
		addr    string
		wantErr string
	}{
		{"healthy", ok.Listener.Addr().String(), ""},
		{"unhealthy", down.Listener.Addr().String(), "503"},
		{"nothing listening", "127.0.0.1:1", "healthcheck"},
		{"bad addr", "nonsense", "addr"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := healthcheck(context.Background(), tt.addr, &out)
			if tt.wantErr == "" && (err != nil || out.String() != "ok\n") {
				t.Fatalf("err %v out %q", err, out.String())
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err %v, want %q", err, tt.wantErr)
			}
		})
	}
}
