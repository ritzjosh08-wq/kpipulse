package main

import (
	"bytes"
	"context"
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
		wantAddr string
		wantData string
		errSub   string
	}{
		{"defaults", nil, ":8080", "", ""},
		{"file", []string{"-config", cfgFile}, ":7000", "from-file", ""},
		{"flags win", []string{"-config", cfgFile, "-addr", ":9000", "-data-dir", "d"}, ":9000", "d", ""},
		{"missing file", []string{"-config", filepath.Join(dir, "none.json")}, "", "", "read config"},
		{"bad flag", []string{"-nope"}, "", "", "not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			o, err := parseFlags(tt.args, &stderr)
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

func TestRunCheck(t *testing.T) {
	var out, errb bytes.Buffer
	if err := run(context.Background(), []string{"-check"}, &out, &errb); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "config ok: 6 metrics") {
		t.Errorf("output %q", out.String())
	}
}
