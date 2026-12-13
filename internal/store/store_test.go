package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/ingest"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

var t0 = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

func clock(t *time.Time) func() time.Time { return func() time.Time { return *t } }

func writeRecords(t *testing.T, dir string, now *time.Time, n int) {
	t.Helper()
	w, err := OpenWAL(dir, 0, clock(now))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, err := w.Append(RecPoint, []byte(fmt.Sprintf(`{"i":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func replayAll(dir string, after uint64) ([]Record, ReplayStats, error) {
	var recs []Record
	st, err := Replay(dir, after, func(r Record) error { recs = append(recs, r); return nil })
	return recs, st, err
}

func TestWALRoundTripAndDamage(t *testing.T) {
	tests := []struct {
		name      string
		damage    func(t *testing.T, path string)
		want      int
		truncated bool
		corrupt   bool
	}{
		{"clean", func(*testing.T, string) {}, 5, false, false},
		{"torn header", func(t *testing.T, p string) { appendBytes(t, p, []byte{9, 0}) }, 5, true, false},
		{"torn body", func(t *testing.T, p string) { appendBytes(t, p, []byte{40, 0, 0, 0, 1, 2, 3, 4, 1, 2}) }, 5, true, false},
		{"zero-filled tail", func(t *testing.T, p string) { appendBytes(t, p, make([]byte, 64)) }, 5, true, false},
		{"bad checksum on last record", func(t *testing.T, p string) { flipByte(t, p, -1) }, 4, true, false},
		{"corrupt first record", func(t *testing.T, p string) { flipByte(t, p, 12) }, 0, false, true},
		{"garbage length mid-file", func(t *testing.T, p string) { flipByte(t, p, 2) }, 0, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			now := t0
			writeRecords(t, dir, &now, 5)
			segs, _ := Segments(dir)
			tt.damage(t, segs[0])
			recs, st, err := replayAll(dir, 0)
			if tt.corrupt {
				if !errors.Is(err, ErrCorrupt) {
					t.Fatalf("err = %v, want ErrCorrupt", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(recs) != tt.want || (st.Truncated > 0) != tt.truncated {
				t.Fatalf("records %d truncated %d", len(recs), st.Truncated)
			}
			for i, r := range recs {
				if r.Seq != uint64(i+1) || r.Type != RecPoint || string(r.Data) != fmt.Sprintf(`{"i":%d}`, i) {
					t.Fatalf("record %d = %+v", i, r)
				}
			}
			// after truncation the log is appendable and replays cleanly
			w, _ := OpenWAL(dir, st.LastSeq, clock(&now))
			if _, err := w.Append(RecAnomaly, []byte("{}")); err != nil {
				t.Fatal(err)
			}
			w.Close()
			recs, _, err = replayAll(dir, 0)
			if err != nil || len(recs) != tt.want+1 {
				t.Fatalf("after append: %d records, %v", len(recs), err)
			}
		})
	}
}

func appendBytes(t *testing.T, path string, b []byte) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(b)
	f.Close()
}

// flipByte corrupts the byte at off (negative: from the end).
func flipByte(t *testing.T, path string, off int) {
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if off < 0 {
		off += len(b)
	}
	b[off] ^= 0xff
	os.WriteFile(path, b, 0o644)
}

func TestWALRotationRetentionAndSkip(t *testing.T) {
	dir := t.TempDir()
	now := t0
	w, _ := OpenWAL(dir, 0, clock(&now))
	for day := 0; day < 4; day++ {
		now = t0.Add(time.Duration(day) * 24 * time.Hour)
		w.Append(RecPoint, []byte("{}"))
		w.Append(RecPoint, []byte("{}"))
	}
	if segs, _ := Segments(dir); len(segs) != 4 {
		t.Fatalf("%d segments", len(segs))
	}
	if w.Seq() != 8 {
		t.Fatalf("seq %d", w.Seq())
	}
	removed, err := w.Retain(t0.Add(48 * time.Hour))
	if err != nil || len(removed) != 2 || removed[0] != "wal-20260302.log" {
		t.Fatalf("removed %v, %v", removed, err)
	}
	w.Close()
	recs, st, err := replayAll(dir, 6)
	if err != nil || len(recs) != 2 || st.Skipped != 2 || st.LastSeq != 8 {
		t.Fatalf("replay after 6: %d records, %+v, %v", len(recs), st, err)
	}
	// a corrupt record in an older segment is never "torn"
	segs, _ := Segments(dir)
	flipByte(t, segs[0], -1)
	if _, _, err := replayAll(dir, 0); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("damage in an older segment: %v", err)
	}
}

// feed runs a processor over a synthetic daily-cycle series and returns
// the points it emitted.
func feed(p *detect.Processor, from, to int) []model.SeriesPoint {
	var out []model.SeriesPoint
	emit := func(r detect.Result) { out = append(out, r.Point) }
	for m := from; m < to; m++ {
		ts := t0.Add(time.Duration(m) * time.Minute).UnixNano()
		v := 1000 + 300*math.Sin(2*math.Pi*float64(m%1440)/1440) + float64(m%7)
		p.Process(ingest.Item{Metric: "revenue", TS: ts, Value: v, Seg: "region=eu"}, ts-int64(time.Minute), emit)
	}
	// close the last bucket: open buckets are not part of a snapshot
	p.Advance(t0.Add(time.Duration(to)*time.Minute).UnixNano(), emit)
	return out
}

func TestCrashRecoveryRestoresBaselines(t *testing.T) {
	dir := t.TempDir()
	now := t0
	cfg := config.Default()
	opts := Options{Dir: dir, History: 5000, Now: clock(&now)}

	st, snap, err := Open(opts)
	if err != nil || snap != nil {
		t.Fatalf("fresh open: %v %v", snap, err)
	}
	if _, err := st.Recover(nil, nil); err != nil {
		t.Fatal(err)
	}
	proc := detect.NewProcessor(cfg, nil, nil)
	pts := feed(proc, 0, 2*1440) // two days: every detector warm
	for _, p := range pts[:2000] {
		st.AppendPoint("revenue", p)
	}
	st.AppendAnomaly(model.Anomaly{Metric: "revenue", TS: t0, Score: -5, Severity: model.SeverityWarning})
	st.AppendIncident(model.Incident{ID: "INC-0001", State: model.StateOpen})
	path, err := st.Checkpoint(context.Background(), func(context.Context) (map[string]detect.MetricSnapshot, []model.Incident, error) {
		return proc.Export(), []model.Incident{{ID: "INC-0001", State: model.StateOpen}}, nil
	})
	if err != nil || path == "" {
		t.Fatalf("checkpoint: %q %v", path, err)
	}
	// after the snapshot: more points and an incident update, then a crash
	// (no Close: buffered records are flushed by Sync, like the background loop)
	for _, p := range pts[2000:] {
		st.AppendPoint("revenue", p)
	}
	st.AppendIncident(model.Incident{ID: "INC-0001", State: model.StateAcknowledged})
	if err := st.wal.Sync(); err != nil {
		t.Fatal(err)
	}

	st2, snap2, err := Open(opts)
	if err != nil || snap2 == nil || snap2.Seq != 2002 {
		t.Fatalf("reopen: snap=%v err=%v", snap2 != nil, err)
	}
	proc2 := detect.NewProcessor(cfg, nil, nil)
	if err := proc2.Import(snap2.Detectors); err != nil {
		t.Fatal(err)
	}
	replayed := 0
	var incidents []model.Incident
	rs, err := st2.Recover(func(metric string, p model.SeriesPoint) {
		// the snapshot's detectors already saw up to the processor's NextClose
		if proc2.Replay(metric, p.TS, float64(p.Value)) {
			replayed++
		}
	}, func(in []model.Incident) { incidents = in })
	if err != nil {
		t.Fatal(err)
	}
	if rs.Points != len(pts)-2000 || rs.Incidents != 1 || len(incidents) != 1 || incidents[0].State != model.StateAcknowledged {
		t.Fatalf("recover %+v incidents %+v", rs, incidents)
	}
	if replayed != 0 { // the processor's state in the snapshot was already ahead of the WAL
		t.Fatalf("replayed %d buckets the detectors had already seen", replayed)
	}
	if s, _ := st2.Series("revenue", SeriesQuery{}); len(s.Points) != len(pts) {
		t.Fatalf("series has %d points, want %d", len(s.Points), len(pts))
	}
	if a := st2.Anomalies(AnomalyQuery{}); len(a) != 1 {
		t.Fatalf("anomalies %d", len(a))
	}
	// Both processors continue identically: the baselines survived the restart.
	next1 := feed(proc, 2*1440, 2*1440+30)
	next2 := feed(proc2, 2*1440, 2*1440+30)
	for i := range next1 {
		if !next2[i].Expected.Valid() || math.Abs(float64(next1[i].Expected-next2[i].Expected)) > 1e-9 {
			t.Fatalf("point %d: expected %v after restart, %v without", i, next2[i].Expected, next1[i].Expected)
		}
	}
	st2.Close()
}

func TestReplayCatchesUpDetectors(t *testing.T) {
	cfg := config.Default()
	proc := detect.NewProcessor(cfg, nil, nil)
	pts := feed(proc, 0, 100)
	fresh := detect.NewProcessor(cfg, nil, nil)
	applied := 0
	for _, p := range pts {
		if fresh.Replay("revenue", p.TS, float64(p.Value)) {
			applied++
		}
	}
	if applied != len(pts) || fresh.Replay("revenue", pts[0].TS, 1) || fresh.Replay("revenue", t0.Add(time.Hour*100), math.NaN()) {
		t.Fatalf("applied %d", applied)
	}
}

func TestSnapshotFallbackAndPrune(t *testing.T) {
	dir := t.TempDir()
	now := t0
	st, _, _ := Open(Options{Dir: dir, Now: clock(&now), KeepSnapshots: 2})
	st.Recover(nil, nil)
	gather := func(context.Context) (map[string]detect.MetricSnapshot, []model.Incident, error) {
		return nil, nil, nil
	}
	for i := 0; i < 3; i++ {
		st.AppendPoint("m", model.SeriesPoint{TS: t0.Add(time.Duration(i) * time.Minute), Value: 1})
		if _, err := st.Checkpoint(context.Background(), gather); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := snapshots(dir)
	if len(all) != 2 {
		t.Fatalf("%d snapshots kept", len(all))
	}
	os.WriteFile(all[1], []byte("not gob"), 0o644)
	snap, err := loadLatest(dir)
	if err != nil || snap.Seq != 2 {
		t.Fatalf("fallback: %+v %v", snap, err)
	}
	os.WriteFile(all[0], []byte("bad"), 0o644)
	if _, err := loadLatest(dir); err == nil {
		t.Fatal("all snapshots bad should fail")
	}
	if _, err := st.Checkpoint(context.Background(), func(context.Context) (map[string]detect.MetricSnapshot, []model.Incident, error) {
		return nil, nil, errors.New("boom")
	}); err == nil {
		t.Fatal("gather error ignored")
	}
	st.Close()
	if st.Durable() != true {
		t.Fatal("durable")
	}
}

func TestMemoryOnlyAndRetention(t *testing.T) {
	now := t0
	st, snap, err := Open(Options{Now: clock(&now), RetentionDays: 1})
	if err != nil || snap != nil || st.Durable() {
		t.Fatal("memory store")
	}
	if _, err := st.Recover(nil, nil); err != nil {
		t.Fatal(err)
	}
	st.AppendAnomaly(model.Anomaly{Metric: "m", TS: t0.Add(-72 * time.Hour)})
	st.AppendAnomaly(model.Anomaly{Metric: "m", TS: t0})
	st.applyRetention()
	if n := len(st.Anomalies(AnomalyQuery{})); n != 1 {
		t.Fatalf("%d anomalies after retention", n)
	}
	if p, _ := st.Checkpoint(context.Background(), nil); p != "" {
		t.Fatal("memory store wrote a snapshot")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	st.Run(ctx)
	st.Close()
}

func TestSeriesQueries(t *testing.T) {
	m := NewMemory(100, 10)
	m.Describe("revenue", "Revenue", "$", "sum")
	m.Describe("latency", "", "ms", "avg")
	for i := 0; i < 10; i++ {
		ts := t0.Add(time.Duration(i) * time.Minute)
		views := []model.DetectorView{{Name: "ewma", Expected: 9, Lower: 8, Upper: 10, Fired: i == 3}}
		m.AddPoint("revenue", model.SeriesPoint{TS: ts, Value: model.Num(i), Count: 1, Expected: 5, Lower: 4, Upper: 6, Anomaly: i == 7, Detectors: views})
		m.AddPoint("latency", model.SeriesPoint{TS: ts, Value: model.Num(i), Expected: 5, Lower: 4, Upper: 6})
	}
	m.AddPoint("revenue", model.SeriesPoint{TS: t0, Value: 99}) // out of order: ignored
	tests := []struct {
		name   string
		metric string
		q      SeriesQuery
		n      int
		first  float64
		anom   int // index with an anomaly, -1 none
		exp0   float64
	}{
		{"all", "revenue", SeriesQuery{}, 10, 0, 7, 5},
		{"range", "revenue", SeriesQuery{From: t0.Add(2 * time.Minute), To: t0.Add(4 * time.Minute)}, 3, 2, -1, 5},
		{"5m sum", "revenue", SeriesQuery{Step: 5 * time.Minute}, 2, 0 + 1 + 2 + 3 + 4, 1, 25},
		{"5m avg", "latency", SeriesQuery{Step: 5 * time.Minute}, 2, 2, -1, 5},
		{"limit", "revenue", SeriesQuery{Limit: 3}, 3, 7, 0, 5},
		{"detector band", "revenue", SeriesQuery{Detector: "ewma"}, 10, 0, 3, 9},
		{"unknown detector", "revenue", SeriesQuery{Detector: "nope", Limit: 1}, 1, 9, -1, math.NaN()},
		{"step below native", "revenue", SeriesQuery{Step: time.Second}, 10, 0, 7, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, ok := m.Series(tt.metric, tt.q)
			if !ok || len(s.Points) != tt.n || float64(s.Points[0].Value) != tt.first {
				t.Fatalf("points %+v", s.Points)
			}
			e := float64(s.Points[0].Expected)
			if e != tt.exp0 && !(math.IsNaN(e) && math.IsNaN(tt.exp0)) {
				t.Fatalf("expected %v, want %v", e, tt.exp0)
			}
			for i, p := range s.Points {
				if p.Anomaly != (i == tt.anom) {
					t.Fatalf("anomaly at %d = %v", i, p.Anomaly)
				}
				if p.Detectors != nil {
					t.Fatal("detector detail leaked")
				}
			}
		})
	}
	if _, ok := m.Series("nope", SeriesQuery{}); ok {
		t.Fatal("unknown metric")
	}
	res := m.Residuals("revenue", t0.Add(9*time.Minute), time.Minute, 3)
	if res[0] != 2 || res[2] != 4 { // values 7..9 minus expected 5
		t.Fatalf("residuals %v", res)
	}
	vals := m.Values("revenue", t0.Add(11*time.Minute), time.Minute, 5)
	if !math.IsNaN(vals[4]) || !math.IsNaN(vals[3]) || vals[2] != 9 || vals[0] != 7 {
		t.Fatalf("values %v", vals)
	}
	info := m.Metrics()
	if len(info) != 2 || info[1].Name != "revenue" || info[1].Points != 10 || info[1].Anomalies != 1 || info[1].Unit != "$" {
		t.Fatalf("info %+v", info)
	}
	if i, ok := m.Info("latency"); !ok || i.Agg != "avg" {
		t.Fatal("Info")
	}
	for i := 0; i < 12; i++ {
		m.AddAnomaly(model.Anomaly{Metric: []string{"a", "b"}[i%2], TS: t0.Add(time.Duration(i) * time.Minute), Severity: model.Severity(i%3 + 1)})
	}
	if got := m.Anomalies(AnomalyQuery{}); len(got) != 10 || !got[0].TS.After(got[1].TS) {
		t.Fatal("newest first, capped")
	}
	if got := m.Anomalies(AnomalyQuery{Metric: "a", MinSeverity: model.SeverityCritical, Limit: 1}); len(got) != 1 || got[0].Metric != "a" || got[0].Severity != model.SeverityCritical {
		t.Fatalf("filtered %+v", got)
	}
	if got := m.Anomalies(AnomalyQuery{Since: t0.Add(10 * time.Minute)}); len(got) != 2 {
		t.Fatalf("since %d", len(got))
	}
}

func BenchmarkWALAppend(b *testing.B) {
	w, _ := OpenWAL(b.TempDir(), 0, nil)
	rec := []byte(`{"metric":"revenue","point":{"ts":"2026-03-02T00:00:00Z","value":1234.5,"count":600,"expected":1200,"lower":1100,"upper":1300}}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		w.Append(RecPoint, rec)
		if i%1000 == 0 {
			w.Sync()
		}
	}
	w.Close()
}

func TestSeriesOfDescribedMetricWithoutData(t *testing.T) {
	m := NewMemory(10, 10)
	m.Describe("revenue", "Gross revenue", "$", "sum")
	tests := []struct {
		metric string
		known  bool
	}{
		{"revenue", true},
		{"nope", false},
	}
	for _, tt := range tests {
		s, ok := m.Series(tt.metric, SeriesQuery{})
		if ok != tt.known || len(s.Points) != 0 || (ok && s.Points == nil) {
			t.Fatalf("%s: ok=%v points=%v", tt.metric, ok, s.Points)
		}
	}
}
