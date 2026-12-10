package main

import (
	"bytes"
	"encoding/json"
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
