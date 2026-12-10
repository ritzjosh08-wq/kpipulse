package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateThenReplay(t *testing.T) {
	file := filepath.Join(t.TempDir(), "events.ndjson")
	var out, errOut bytes.Buffer
	if code := run([]string{"generate", "-out", file, "-minutes", "520", "-seed", "42"}, &out, &errOut); code != 0 {
		t.Fatalf("generate exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "wrote 18720 events") {
		t.Fatalf("generate output: %s", errOut.String())
	}

	out.Reset()
	if code := run([]string{"replay", "-file", file}, &out, &errOut); code != 0 {
		t.Fatalf("replay exit %d: %s", code, errOut.String())
	}
	text := out.String()
	for _, want := range []string{"conversion_rate", "device=android", "channel=paid", "TOP CAUSE"} {
		if !strings.Contains(text, want) {
			t.Errorf("text report missing %q:\n%s", want, text)
		}
	}

	out.Reset()
	run([]string{"replay", "-file", file, "-format", "markdown"}, &out, &errOut)
	md := out.String()
	for _, want := range []string{"# KPI Pulse incident report", "## Executive summary", "2 separate problems", "| ID | KPI |"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown report missing %q:\n%s", want, md)
		}
	}

	out.Reset()
	run([]string{"replay", "-file", file, "-format", "json"}, &out, &errOut)
	var rep Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("json report: %v", err)
	}
	if len(rep.Episodes) != 2 || rep.Summary.Events != 18720 || rep.Episodes[0].Impact >= 0 {
		t.Fatalf("json report summary = %+v, episodes = %d", rep.Summary, len(rep.Episodes))
	}
}

func TestCLIErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	cases := map[string][]string{
		"no args":        {},
		"unknown":        {"explode"},
		"replay no file": {"replay"},
		"bad format":     {"replay", "-file", "x", "-format", "pdf"},
		"missing file":   {"replay", "-file", filepath.Join(t.TempDir(), "nope.ndjson")},
		"bad minutes":    {"generate", "-out", "-", "-minutes", "0"},
	}
	for name, args := range cases {
		if code := run(args, &out, &errOut); code == 0 {
			t.Errorf("%s: exit 0", name)
		}
	}
	if code := run([]string{"help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "Usage") {
		t.Error("help failed")
	}
}

func TestQuietReplayHasNoIncidents(t *testing.T) {
	file := filepath.Join(t.TempDir(), "quiet.ndjson")
	var out, errOut bytes.Buffer
	run([]string{"generate", "-out", file, "-minutes", "300", "-quiet"}, &out, &errOut)
	out.Reset()
	run([]string{"replay", "-file", file, "-format", "markdown"}, &out, &errOut)
	if !strings.Contains(out.String(), "No incidents were detected") {
		t.Fatalf("quiet report:\n%s", out.String())
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
}

func TestThousands(t *testing.T) {
	for in, want := range map[float64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -182242.4: "-182,242"} {
		if got := thousands(in); got != want {
			t.Errorf("thousands(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestHTMLReportBenchAndVersion(t *testing.T) {
	file := filepath.Join(t.TempDir(), "events.ndjson")
	var out, errOut bytes.Buffer
	if code := run([]string{"generate", "-out", file, "-minutes", "540"}, &out, &errOut); code != 0 {
		t.Fatalf("generate: %s", errOut.String())
	}
	out.Reset()
	if code := run([]string{"replay", "-file", file, "-format", "html"}, &out, &errOut); code != 0 {
		t.Fatalf("replay html: %s", errOut.String())
	}
	html := out.String()
	for _, want := range []string{"<!doctype html>", "KPI Pulse incident report", "<svg", "region=eu → device=", "device=android"} {
		if !strings.Contains(html, want) {
			t.Errorf("html report missing %q", want)
		}
	}
	for _, bad := range []string{"<script", "http://", "https://", "ZgotmplZ", "<no value>"} {
		if strings.Contains(html, bad) {
			t.Errorf("html report is not self-contained or mis-escaped: contains %q", bad)
		}
	}

	out.Reset()
	if code := run([]string{"bench", "-seeds", "1", "-minutes", "540", "-json"}, &out, &errOut); code != 0 {
		t.Fatalf("bench: %s", errOut.String())
	}
	var sum struct {
		Runs      int     `json:"runs"`
		Detected  int     `json:"detected"`
		Incidents int     `json:"incidents"`
		EPS       float64 `json:"events_per_second"`
	}
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil || sum.Runs != 1 || sum.Detected != sum.Incidents || sum.EPS <= 0 {
		t.Fatalf("bench summary %+v (%v)", sum, err)
	}
	if code := run([]string{"bench", "-minutes", "10"}, &out, &errOut); code != 1 {
		t.Fatalf("bench with too few minutes: exit %d", code)
	}

	out.Reset()
	if run([]string{"version"}, &out, &errOut) != 0 || !strings.HasPrefix(out.String(), "kpipulse dev") {
		t.Fatalf("version = %q", out.String())
	}
}

func TestLoadAlerts(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "alerts.json")
	t.Setenv("HOOK", "http://127.0.0.1:1/hook")
	_ = os.WriteFile(good, []byte(`{"webhooks":[{"id":"ops","url":"$HOOK","format":"slack"}],
		"rules":[{"name":"critical","notifier":"ops","min_severity":"critical"}]}`), 0o600)
	if _, err := loadAlerts(good, quietLog()); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(bad, []byte(`{"rules":[{"name":"x","notifier":"missing"}]}`), 0o600)
	if _, err := loadAlerts(bad, quietLog()); err == nil {
		t.Fatal("rule with unknown notifier accepted")
	}
	_ = os.WriteFile(bad, []byte(`{"hooks":[]}`), 0o600)
	if _, err := loadAlerts(bad, quietLog()); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
