package eval

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestGenerateDeterministic(t *testing.T) {
	a, b := Generate(7), Generate(7)
	if !reflect.DeepEqual(a.Events, b.Events) || len(a.Rows) != len(b.Rows) || a.Rows[1000] != b.Rows[1000] {
		t.Fatal("same seed, different data")
	}
	if c := Generate(9); reflect.DeepEqual(a.Events, c.Events) {
		t.Fatal("different seeds, same events")
	}
}

func TestGenerateScenarios(t *testing.T) {
	tests := []struct {
		seed      uint64
		split     string
		day       string
		anomalies int
		gaps      int
	}{
		{1, "tune", CondSeasonal, 0, 0}, // kind 0: a clean day
		{2, "test", CondWeekend, 4, 0},
		{3, "tune", CondWeekend, 4, 0},
		{5, "tune", CondHoliday, 4, 0},
		{7, "tune", CondSeasonal, 4, 2}, // kind 3: gaps
		{9, "tune", CondSeasonal, 4, 0},
		{12, "test", CondSeasonal, 0, 0},
	}
	for _, tt := range tests {
		t.Run(Generate(tt.seed).Split+"/"+FileName(tt.seed), func(t *testing.T) {
			d := Generate(tt.seed)
			if d.Split != tt.split || d.DayKind != tt.day {
				t.Fatalf("split %s day %s", d.Split, d.DayKind)
			}
			if tt.day == CondWeekend && d.ScoredFrom.Weekday() != time.Saturday {
				t.Errorf("weekend scored day is a %s", d.ScoredFrom.Weekday())
			}
			var anomalies, gaps int
			ids := map[string]Event{}
			for _, e := range d.Events {
				ids[e.ID] = e
				if e.IsAnomaly {
					anomalies++
					if e.Start.Before(d.ScoredFrom) || e.End.After(d.End) {
						t.Errorf("%s outside the scored day", e.ID)
					}
					if e.Type != TypeVariance && e.EffectPct < 0 && e.Share < -e.EffectPct/100/0.9-1e-9 {
						t.Errorf("%s: a %.1f%% drop cannot fit in %s (share %.3f)", e.ID, e.EffectPct, e.Root, e.Share)
					}
				}
				if e.Type == CondGap {
					gaps++
				}
			}
			if anomalies != tt.anomalies || gaps != tt.gaps {
				t.Fatalf("anomalies %d gaps %d", anomalies, gaps)
			}
			want := int(d.End.Sub(d.Start)/Step) * len(leaves) * len(Metrics)
			missing := 0
			for _, e := range d.Events {
				if e.Type == CondGap {
					missing += int(e.End.Sub(e.Start)/Step) * len(leaves) * len(Metrics)
				}
			}
			if len(d.Rows) != want-missing {
				t.Fatalf("%d rows, want %d", len(d.Rows), want-missing)
			}
			for _, r := range d.Rows {
				if r.Value < 0 {
					t.Fatalf("negative value %+v", r)
				}
				if !r.IsAnomaly {
					continue
				}
				e, ok := ids[r.AnomalyID]
				l := leaf{Region: r.Region, Channel: r.Channel, Device: r.Device}
				if !ok || r.Type != e.Type || r.Root != e.Root || r.TS.Before(e.Start) || !r.TS.Before(e.End) || !inRoot(l, e.Root) {
					t.Fatalf("row label %+v does not match its event %+v", r, e)
				}
			}
		})
	}
}

func TestCSVRoundTrip(t *testing.T) {
	d := Generate(4)
	var buf bytes.Buffer
	if err := WriteCSV(&buf, d.Rows[:500]); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(buf.String(), "ts,metric,value,region,channel,device,is_anomaly,anomaly_id,anomaly_type,root_segment\n") {
		t.Fatalf("header: %q", buf.String()[:80])
	}
	rows, err := ReadCSV(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rows, d.Rows[:500]) {
		t.Fatal("round trip changed rows")
	}
	for _, bad := range []string{"a,b\n", strings.Join(CSVHeader, ",") + "\nnot-a-time,revenue,1,EU,web,desktop,0,,,\n",
		strings.Join(CSVHeader, ",") + "\n2026-01-01T00:00:00Z,revenue,1,EU,web,desktop,2,,,\n"} {
		if _, err := ReadCSV(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestWriteDirAndLoad(t *testing.T) {
	dir := t.TempDir()
	m, err := WriteDir(dir, 3, 2, "test")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadManifest(dir)
	if err != nil || len(got.Seeds) != 2 || got.Seeds[1].Seed != 4 || got.Seeds[0].SHA256 != m.Seeds[0].SHA256 {
		t.Fatalf("manifest %+v (%v)", got.Seeds, err)
	}
	rows, match, err := Load(dir, got.Seeds[0])
	if err != nil || !match || len(rows) != got.Seeds[0].Rows {
		t.Fatalf("load: %d rows, match %v (%v)", len(rows), match, err)
	}
	// a missing or edited file is regenerated and matches again
	os.Remove(filepath.Join(dir, got.Seeds[1].File))
	if rows, match, err := Load(dir, got.Seeds[1]); err != nil || !match || len(rows) != got.Seeds[1].Rows {
		t.Fatalf("regenerate missing: %d rows, %v (%v)", len(rows), match, err)
	}
	os.WriteFile(filepath.Join(dir, got.Seeds[0].File), []byte(strings.Join(CSVHeader, ",")+"\n"), 0o644)
	if rows, match, err := Load(dir, got.Seeds[0]); err != nil || !match || len(rows) != got.Seeds[0].Rows {
		t.Fatalf("regenerate edited: %d rows, %v (%v)", len(rows), match, err)
	}
	// data from another platform (a different reference hash) is used but flagged
	other := got.Seeds[0]
	other.SHA256 = strings.Repeat("0", 64)
	if rows, match, err := Load(dir, other); err != nil || match || len(rows) != other.Rows {
		t.Fatalf("other platform: %d rows, %v (%v)", len(rows), match, err)
	}
	// a manifest from another generator version is refused
	b, _ := os.ReadFile(filepath.Join(dir, "MANIFEST.json"))
	os.WriteFile(filepath.Join(dir, "MANIFEST.json"), bytes.Replace(b, []byte(GeneratorVersion), []byte("eval-gen/0"), 1), 0o644)
	if _, err := ReadManifest(dir); err == nil {
		t.Fatal("old manifest accepted")
	}
}

func TestParseNAB(t *testing.T) {
	data := "timestamp,value\n2014-01-01 00:00:00,1\n2014-01-01 00:05:00,2\n2014-01-01 00:10:00,9\n2014-01-01 00:15:00,2\n"
	tests := []struct {
		name    string
		data    string
		wins    [][2]string
		labeled int
		wantErr bool
	}{
		{"window", data, [][2]string{{"2014-01-01 00:10:00.000000", "2014-01-01 00:10:00.000000"}}, 1, false},
		{"no windows", data, nil, 0, false},
		{"bad header", "ts,v\n", nil, 0, true},
		{"bad window", data, [][2]string{{"yesterday", "today"}}, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := parseNAB("realKnownCause/x.csv", strings.NewReader(tt.data), tt.wins)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err %v", err)
			}
			if err != nil {
				return
			}
			n := 0
			for _, r := range s.Rows {
				if r.IsAnomaly {
					n++
				}
			}
			if n != tt.labeled || s.Step != 5*time.Minute || s.Rows[0].Metric != "x" || len(s.Events) != len(tt.wins) {
				t.Fatalf("labeled %d step %s events %d", n, s.Step, len(s.Events))
			}
		})
	}
}
