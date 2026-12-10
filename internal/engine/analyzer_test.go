package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

var base = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

// gridWindow builds one minute of device × region traffic. Every cell
// has 1000 sessions and 30 orders unless fail(device, region) is true,
// in which case it has no orders.
func gridWindow(minute int, fail func(device, region string) bool) *stream.Window {
	start := base.Add(time.Duration(minute) * time.Minute)
	w := stream.NewWindow(start, time.Minute)
	for _, d := range []string{"android", "ios", "web"} {
		for _, r := range []string{"apac", "eu", "us"} {
			orders := 30.0
			if fail != nil && fail(d, r) {
				orders = 0
			}
			w.Add(stream.Event{Time: start, Dims: map[string]string{"device": d, "region": r},
				Measures: map[string]float64{"sessions": 1000, "orders": orders, "revenue": orders * 50}})
		}
	}
	return w
}

func TestAnalyzerDrillsIntoTwoDimensionalCause(t *testing.T) {
	a, err := NewAnalyzer(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	for m := 0; m < 40; m++ {
		if br := a.Process(gridWindow(m, nil)); len(br.Anomalies) != 0 {
			t.Fatalf("minute %d: anomaly on flat traffic: %+v", m, br.Anomalies)
		}
	}
	br := a.Process(gridWindow(40, func(d, r string) bool { return d == "android" && r == "eu" }))
	var conv *Anomaly
	for i := range br.Anomalies {
		if br.Anomalies[i].KPI == "conversion_rate" {
			conv = &br.Anomalies[i]
		}
	}
	if conv == nil {
		t.Fatalf("no conversion anomaly: %+v", br.Anomalies)
	}
	if len(conv.Causes) == 0 {
		t.Fatal("no causes")
	}
	path := conv.Causes[0].Path()
	sort.Strings(path)
	if want := []string{"device=android", "region=eu"}; !reflect.DeepEqual(path, want) {
		t.Fatalf("path = %v, want %v", path, want)
	}
	if conv.Confidence <= 0 || conv.Confidence > 1 || conv.Impact >= 0 {
		t.Fatalf("anomaly = %+v", conv)
	}
	// An 11% revenue loss with an enormous z-score is critical.
	if conv.Severity != "critical" {
		t.Fatalf("severity = %s", conv.Severity)
	}
}

func TestAnalyzerUniformSegmentFailureDoesNotDrill(t *testing.T) {
	a, _ := NewAnalyzer(DefaultConfig())
	for m := 0; m < 40; m++ {
		a.Process(gridWindow(m, nil))
	}
	br := a.Process(gridWindow(40, func(d, _ string) bool { return d == "android" }))
	for _, an := range br.Anomalies {
		if an.KPI != "conversion_rate" {
			continue
		}
		if p := an.Causes[0].Path(); !reflect.DeepEqual(p, []string{"device=android"}) {
			t.Fatalf("path = %v, want only device=android", p)
		}
		return
	}
	t.Fatal("no conversion anomaly")
}

func TestReconfigureKeepsUnchangedDetectors(t *testing.T) {
	a, _ := NewAnalyzer(DefaultConfig())
	for m := 0; m < 30; m++ {
		a.Process(gridWindow(m, nil))
	}
	before := map[string]any{}
	for i, k := range a.KPIs() {
		before[k.Name] = a.ens[i]
	}
	cfg := DefaultConfig()
	cfg.KPIs[1].Expr = "sum(orders) * 1" // folds to the same tree but text differs
	cfg.KPIs = append(cfg.KPIs, KPIConfig{Name: "aov_eu", Expr: "sum(revenue) / count()"})
	if err := a.Reconfigure(cfg); err != nil {
		t.Fatal(err)
	}
	for i, k := range a.KPIs() {
		same := before[k.Name] == any(a.ens[i])
		switch k.Name {
		case "orders", "aov_eu":
			if same {
				t.Errorf("%s kept its old detector", k.Name)
			}
		default:
			if !same {
				t.Errorf("%s lost its detector state", k.Name)
			}
		}
	}
	// Unchanged KPIs keep scoring without a new warm-up.
	if br := a.Process(gridWindow(30, nil)); !br.Points["sessions"].Expected.Valid() {
		t.Fatal("sessions forecast lost after reload")
	}
	bad := DefaultConfig()
	bad.Bucket = Duration(5 * time.Minute)
	if err := a.Reconfigure(bad); !errors.Is(err, ErrBucketChange) {
		t.Fatalf("bucket change err = %v", err)
	}
}

func TestValidateReportsAllErrors(t *testing.T) {
	cfg := Config{KPIs: []KPIConfig{
		{Name: "a", Expr: "sum(x) +"},
		{Name: "a", Expr: "sum(x)", Direction: "sideways"},
		{Name: "b", Expr: "sum(x)", Format: "emoji"},
		{Expr: "sum(x)"},
	}}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("invalid config validated")
	}
	for _, want := range []string{"unexpected end", "duplicate kpi name", "invalid direction", "invalid format", "kpi #4 has no name"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q:\n%v", want, err)
		}
	}
	ok := DefaultConfig()
	if err := ok.Validate(); err != nil || ok.KPIs[3].Format != FormatPercent || !ok.KPIs[3].HasTag("funnel") {
		t.Fatalf("default config: %v %+v", err, ok.KPIs[3])
	}
}

func TestExampleConfigLoads(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join("..", "..", "configs", "kpis.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.History != 1440 || len(cfg.KPIs) != 6 || cfg.KPIs[2].Format != FormatCurrency {
		t.Fatalf("example config = %+v", cfg)
	}
	if _, err := LoadConfig("does-not-exist.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file err = %v", err)
	}
}

func TestWatchConfigReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kpis.json")
	write := func(body string, mod time.Time) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"kpis":[{"name":"a","expr":"sum(x)"}]}`, base)
	got := make(chan Config, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go WatchConfig(ctx, path, 5*time.Millisecond, nil, func(c Config) error { got <- c; return nil })

	time.Sleep(30 * time.Millisecond)
	write(`{"kpis":[{"name":"a","expr":"sum(x) +"}]}`, base.Add(time.Hour)) // invalid: skipped
	time.Sleep(30 * time.Millisecond)
	write(`{"kpis":[{"name":"a","expr":"sum(x)"},{"name":"b","expr":"count()"}]}`, base.Add(2*time.Hour))
	select {
	case c := <-got:
		if len(c.KPIs) != 2 {
			t.Fatalf("reloaded %d kpis", len(c.KPIs))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("config change not picked up")
	}
	if len(got) != 0 {
		t.Fatal("invalid config was applied")
	}
}

func TestParallelIsBounded(t *testing.T) {
	var cur, peak atomic.Int32
	var mu sync.Mutex
	seen := map[int]bool{}
	parallel(50, 3, func(i int) {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		mu.Lock()
		seen[i] = true
		mu.Unlock()
		cur.Add(-1)
	})
	if peak.Load() > 3 || len(seen) != 50 {
		t.Fatalf("peak %d workers, %d tasks run", peak.Load(), len(seen))
	}
}
