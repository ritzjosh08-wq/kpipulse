package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
)

var t0 = time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)

func bucket(m int, anomalies ...model.Anomaly) model.BucketResult {
	at := t0.Add(time.Duration(m) * time.Minute)
	return model.BucketResult{Start: at, End: at.Add(time.Minute),
		Points:    map[string]model.Point{"orders": {Time: at, Value: num.Float(m), Expected: num.Float(m)}},
		Anomalies: anomalies}
}

func TestMemoryStoreQueries(t *testing.T) {
	s := New(3)
	s.SetKPIs([]model.KPIInfo{{Name: "orders", Format: "number"}})
	for m := 0; m < 5; m++ {
		sev := []string{"minor", "major", "critical"}[m%3]
		_ = s.ApplyBucket(bucket(m, model.Anomaly{ID: "A00000" + string(rune('0'+m)), KPI: "orders", Severity: sev}))
	}
	k := s.KPIs(0, time.Time{}, time.Time{})
	if len(k) != 1 || len(k[0].Points) != 3 || k[0].Points[0].Value != 2 || k[0].Points[2].Value != 4 {
		t.Fatalf("ring kept %+v", k)
	}
	if got, _ := s.KPI("orders", 0, t0.Add(3*time.Minute), t0.Add(4*time.Minute)); len(got.Points) != 1 || got.Points[0].Value != 3 {
		t.Fatalf("time range = %+v", got.Points)
	}
	if got, _ := s.KPI("orders", 1, time.Time{}, time.Time{}); len(got.Points) != 1 || got.Points[0].Value != 4 {
		t.Fatalf("last 1 = %+v", got.Points)
	}
	if _, ok := s.KPI("nope", 0, time.Time{}, time.Time{}); ok {
		t.Fatal("unknown KPI found")
	}
	if a := s.Anomalies(AnomalyQuery{MinSeverity: "major"}); len(a) != 3 || a[0].ID != "A000004" {
		t.Fatalf("major+ anomalies = %+v", a)
	}
	if a := s.Anomalies(AnomalyQuery{Limit: 2, KPI: "orders"}); len(a) != 2 {
		t.Fatalf("limit = %d", len(a))
	}
	if a := s.Anomalies(AnomalyQuery{KPI: "revenue"}); len(a) != 0 {
		t.Fatal("kpi filter ignored")
	}
}

func TestIncidentOrderingAndEviction(t *testing.T) {
	s, _ := Open(Options{MaxIncidents: 3})
	put := func(id, status string, start int) {
		_ = s.PutIncident(model.Incident{ID: id, Status: status, Start: t0.Add(time.Duration(start) * time.Minute),
			End: t0.Add(time.Duration(start+5) * time.Minute)})
	}
	put("INC-0001", model.StatusResolved, 1)
	put("INC-0002", model.StatusOpen, 2)
	put("INC-0003", model.StatusResolved, 3)
	put("INC-0004", model.StatusAcknowledged, 4) // evicts INC-0001, the oldest finished one
	all := s.Incidents("")
	ids := []string{}
	for _, i := range all {
		ids = append(ids, i.ID)
	}
	if got := strings.Join(ids, ","); got != "INC-0004,INC-0002,INC-0003" {
		t.Fatalf("order = %s", got)
	}
	if a := s.Incidents("active"); len(a) != 2 {
		t.Fatalf("active = %d", len(a))
	}
	if _, ok := s.Incident("INC-0001"); ok {
		t.Fatal("oldest finished incident not evicted")
	}
	if _, inc := s.MaxSeq(); inc != 4 {
		t.Fatalf("max incident seq = %d", inc)
	}
}

func TestWALRecovery(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Options{Dir: dir, SyncInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for m := 0; m < 4; m++ {
		if err := s.ApplyBucket(bucket(m, model.Anomaly{ID: "A000010", KPI: "orders"})); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.PutIncident(model.Incident{ID: "INC-0007", Status: model.StatusOpen})
	_ = s.PutCalibration([]detect.CalibrationStats{{KPI: "orders", FalsePositives: 2, Multiplier: 1.21}})
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash mid-write: a torn record at the end of the WAL.
	f, _ := os.OpenFile(filepath.Join(dir, walFile), os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(`{"b":{"start":"2026-`)
	f.Close()

	r, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
	defer r.Close()
	r.SetKPIs([]model.KPIInfo{{Name: "orders"}})
	if k := r.KPIs(0, time.Time{}, time.Time{}); len(k[0].Points) != 4 {
		t.Fatalf("recovered %d points", len(k[0].Points))
	}
	if _, ok := r.Incident("INC-0007"); !ok {
		t.Fatal("incident not recovered")
	}
	if c := r.Calibration(); len(c) != 1 || c[0].Multiplier != 1.21 {
		t.Fatalf("calibration = %+v", c)
	}
	if a, i := r.MaxSeq(); a != 10 || i != 7 {
		t.Fatalf("MaxSeq = %d, %d", a, i)
	}
	// The torn tail was cut off, so new records append cleanly.
	_ = r.ApplyBucket(bucket(4))
	if err := r.Sync(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, walFile))
	if strings.Contains(string(b), `"2026-{`) || strings.Count(string(b), "\n") != 7 {
		t.Fatalf("wal after recovery:\n%s", b)
	}
}

func TestCorruptMiddleRecordFails(t *testing.T) {
	dir := t.TempDir()
	body := "{\"i\":{\"id\":\"INC-0001\"}}\nnot json\n{\"i\":{\"id\":\"INC-0002\"}}\n"
	if err := os.WriteFile(filepath.Join(dir, walFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Options{Dir: dir}); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("err = %v, want ErrCorrupt at line 2", err)
	}
}

func TestSnapshotTruncatesWAL(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Options{Dir: dir, SnapshotEvery: 3, SyncInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	for m := 0; m < 4; m++ { // snapshot after the 3rd bucket, 1 record in the new WAL
		_ = s.ApplyBucket(bucket(m))
	}
	time.Sleep(20 * time.Millisecond) // let the sync loop flush
	b, _ := os.ReadFile(filepath.Join(dir, walFile))
	if n := strings.Count(string(b), "\n"); n != 1 {
		t.Fatalf("wal has %d records after snapshot, want 1", n)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := Open(Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.SetKPIs([]model.KPIInfo{{Name: "orders"}})
	if k := r.KPIs(0, time.Time{}, time.Time{}); len(k[0].Points) != 4 {
		t.Fatalf("recovered %d points after snapshot+wal", len(k[0].Points))
	}
	if err := r.Close(); err != nil || r.Close() != nil {
		t.Fatalf("close: %v", err)
	}
}

func BenchmarkApplyBucketWAL(b *testing.B) {
	s, err := Open(Options{Dir: b.TempDir(), SnapshotEvery: 1 << 30})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	br := bucket(1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = s.ApplyBucket(br)
	}
}
