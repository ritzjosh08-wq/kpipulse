// Package eval measures how well KPI Pulse finds incidents and their root
// cause. It generates labelled datasets (Generate, WriteCSV, Manifest),
// replays them through the real ingest → detect → root cause → alert
// pipeline (Replay) and scores the result at event and point level (Score).
package eval

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GeneratorVersion changes whenever the same seed would produce different
// data; MANIFEST.json records it and kpieval refuses a mismatch.
const GeneratorVersion = "eval-gen/2"

// Step is the bucket width the datasets are built for.
const Step = time.Minute

// Metrics in every dataset. Both are sums over the segments; orders count
// completed orders and revenue is their value, so an incident moves both.
var Metrics = []string{"revenue", "orders"}

// Anomaly types (labelled is_anomaly=1).
const (
	TypeSpike    = "spike"
	TypeDip      = "dip"
	TypeShift    = "level_shift"
	TypeDrift    = "drift"
	TypeVariance = "variance_burst"
)

// AnomalyTypes lists the labelled anomaly types in report order.
var AnomalyTypes = []string{TypeSpike, TypeDip, TypeShift, TypeDrift, TypeVariance}

// Conditions that are not anomalies (is_anomaly=0): they test that normal
// but unusual traffic does not raise alarms.
const (
	CondSeasonal = "seasonal" // an ordinary weekday: daily cycle and noise only
	CondWeekend  = "weekend"  // the scored day is a Saturday: lower, later traffic
	CondHoliday  = "holiday"  // the scored day is a public holiday: much lower, flatter
	CondGap      = "missing_gap"
)

// leaf is one region × channel × device slice of the shop.
type leaf struct {
	Region, Channel, Device string
	Share                   float64 // of orders
	AOV                     float64 // average order value
}

func (l leaf) path() []string {
	return []string{"region=" + l.Region, "channel=" + l.Channel, "device=" + l.Device}
}

// leaves: 3 regions × 4 devices; shares sum to 1.
var leaves = func() []leaf {
	regions := []struct {
		name       string
		share, aov float64
	}{{"EU", 0.38, 61}, {"US", 0.42, 72}, {"APAC", 0.20, 49}}
	devices := []struct {
		channel, device string
		share, aov      float64
	}{{"web", "desktop", 0.46, 1.1}, {"web", "tablet", 0.06, 1.0}, {"mobile", "ios", 0.29, 0.95}, {"mobile", "android", 0.19, 0.85}}
	var out []leaf
	for _, r := range regions {
		for _, d := range devices {
			out = append(out, leaf{r.name, d.channel, d.device, r.share * d.share, r.aov * d.aov})
		}
	}
	return out
}()

// OrdersPerMinute is the mean total at the daily peak of a weekday.
const OrdersPerMinute = 600

// Event is one labelled anomaly or non-anomalous condition in a dataset.
type Event struct {
	ID    string    `json:"id"`
	Type  string    `json:"type"`
	Start time.Time `json:"start"`
	End   time.Time `json:"end"` // exclusive
	// Root is the affected segment, e.g. "region=EU/channel=mobile"; empty
	// when every segment is affected.
	Root      string  `json:"root_segment"`
	IsAnomaly bool    `json:"is_anomaly"`
	Share     float64 `json:"share,omitempty"`      // affected share of orders
	EffectPct float64 `json:"effect_pct,omitempty"` // designed change of the total at the peak, percent
}

// Dataset is one generated seed.
type Dataset struct {
	Seed       uint64
	Split      string    // "tune" or "test"
	DayKind    string    // CondSeasonal, CondWeekend or CondHoliday for the scored day
	Start      time.Time // first bucket
	ScoredFrom time.Time // the first day only warms the detectors up
	End        time.Time // exclusive
	Events     []Event   // anomalies and conditions, by start
	Rows       []Row
}

// Row is one CSV line: one metric of one leaf segment in one minute.
type Row struct {
	TS        time.Time
	Metric    string
	Value     float64
	Region    string
	Channel   string
	Device    string
	IsAnomaly bool
	AnomalyID string
	Type      string
	Root      string
}

// SplitOf assigns seeds to the tuning or the test split: odd seeds tune,
// even seeds test, so the split never depends on how many were generated.
func SplitOf(seed uint64) string {
	if seed%2 == 1 {
		return "tune"
	}
	return "test"
}

// kindOf cycles every split through all scenario kinds.
func kindOf(seed uint64) int { return int(seed/2) % 6 }

// Generate builds the dataset for one seed: two days at one-minute
// resolution, the first a clean warm-up day and the second the scored day
// with up to four injected anomalies and, depending on the seed, a
// weekend, a holiday or missing-data gaps.
func Generate(seed uint64) Dataset {
	rng := rand.New(rand.NewPCG(seed, 0x6b7069))
	kind := kindOf(seed)
	d := Dataset{Seed: seed, Split: SplitOf(seed), DayKind: CondSeasonal}
	// a Friday for weekends, otherwise a Tuesday; spread over the year
	base := time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 7*int(seed%40))
	if kind == 1 {
		base = base.AddDate(0, 0, 3)
		d.DayKind = CondWeekend
	} else if kind == 2 {
		d.DayKind = CondHoliday
	}
	d.Start = base
	d.ScoredFrom = base.Add(24 * time.Hour)
	d.End = base.Add(48 * time.Hour)
	if d.DayKind != CondSeasonal {
		d.Events = append(d.Events, Event{ID: fmt.Sprintf("s%02d-%s", seed, d.DayKind), Type: d.DayKind, Start: d.ScoredFrom, End: d.End})
	}

	nAnom := 4
	if kind == 0 {
		nAnom = 0
		d.Events = append(d.Events, Event{ID: fmt.Sprintf("s%02d-clean", seed), Type: CondSeasonal, Start: d.ScoredFrom, End: d.End})
	}
	// four slots of six hours; each anomaly starts in the first half of its
	// slot so it ends (with grace) before the next one
	for k := 0; k < nAnom; k++ {
		typ := AnomalyTypes[(int(seed)*4+k)%len(AnomalyTypes)]
		slot := d.ScoredFrom.Add(time.Duration(k*6)*time.Hour + 30*time.Minute)
		start := slot.Add(time.Duration(rng.IntN(150)) * time.Minute)
		d.Events = append(d.Events, newAnomaly(rng, fmt.Sprintf("s%02d-a%d", seed, k+1), typ, start))
	}
	if kind == 3 {
		for k := 0; k < 2; k++ {
			// in the quiet second half of the slots, away from the anomalies
			start := d.ScoredFrom.Add(time.Duration(k*12+4)*time.Hour + time.Duration(rng.IntN(60))*time.Minute)
			d.Events = append(d.Events, Event{ID: fmt.Sprintf("s%02d-g%d", seed, k+1), Type: CondGap, Start: start, End: start.Add(time.Duration(5+rng.IntN(16)) * time.Minute)})
		}
	}
	sort.Slice(d.Events, func(i, j int) bool { return d.Events[i].Start.Before(d.Events[j].Start) })
	d.Rows = d.rows(rng)
	return d
}

// newAnomaly draws the shape, size and scope of one anomaly. Sizes are a
// change of the total (designed so the easiest are about 10σ of the
// one-minute noise at the daily peak and the hardest about 2σ at night),
// because the detectors watch totals. A localized drop must fit in its
// segment, so it only goes to segments with at least size/0.9 of the
// orders; rises can hit any segment, which makes some of them a large
// multiple of a small segment, like bot traffic.
func newAnomaly(rng *rand.Rand, id, typ string, start time.Time) Event {
	e := Event{ID: id, Type: typ, Start: start, IsAnomaly: true, Share: 1}
	minutes := func(lo, hi int) time.Duration { return time.Duration(lo+rng.IntN(hi-lo+1)) * time.Minute }
	sign := 1.0
	if rng.IntN(2) == 0 {
		sign = -1
	}
	u := func(lo, hi float64) float64 { return lo + (hi-lo)*rng.Float64() }
	switch typ {
	case TypeSpike:
		e.End = start.Add(minutes(1, 5))
		e.EffectPct = u(15, 60)
	case TypeDip:
		e.End = start.Add(minutes(5, 30))
		e.EffectPct = -u(12, 50)
	case TypeShift:
		e.End = start.Add(minutes(60, 180))
		e.EffectPct = sign * u(10, 30)
	case TypeDrift:
		e.End = start.Add(minutes(60, 180))
		e.EffectPct = sign * u(15, 40)
	case TypeVariance:
		e.End = start.Add(minutes(30, 90))
		e.EffectPct = u(3, 6) * 100 // noise sd of the total ×3…6
	}
	e.EffectPct = math.Round(e.EffectPct*10) / 10
	if rng.Float64() < 0.6 { // localized
		need := 0.0
		if typ != TypeVariance && e.EffectPct < 0 {
			need = -e.EffectPct / 100 / 0.9
		}
		depth := 1 + rng.IntN(3)
		for ; depth >= 1; depth-- {
			var fit []string
			for _, p := range segmentPaths(depth) {
				if shareOf(p) >= need {
					fit = append(fit, p)
				}
			}
			if len(fit) > 0 {
				e.Root = fit[rng.IntN(len(fit))]
				e.Share = shareOf(e.Root)
				break
			}
		}
	}
	return e
}

// segmentPaths lists the distinct segments at a drill-down depth (1:
// region, 2: region/channel, 3: region/channel/device) in a fixed order.
func segmentPaths(depth int) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range leaves {
		p := strings.Join(l.path()[:depth], "/")
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func shareOf(root string) float64 {
	s := 0.0
	for _, l := range leaves {
		if inRoot(l, root) {
			s += l.Share
		}
	}
	return s
}

func inRoot(l leaf, root string) bool {
	if root == "" {
		return true
	}
	p := strings.Join(l.path(), "/")
	return p == root || strings.HasPrefix(p, root+"/")
}

// level is the expected share of the weekday peak at a time of day.
func level(t time.Time, kind string) float64 {
	h := float64(t.Hour()) + float64(t.Minute())/60
	switch kind {
	case CondWeekend: // later, lower
		return 0.8 * diurnal(h-1.5)
	case CondHoliday: // much lower, flatter
		return 0.62 * (0.35 + 0.65*diurnal(h-1))
	}
	return diurnal(h)
}

// diurnal is a smooth day: lowest near 04:00 (35% of peak), highest in the
// afternoon, with a small evening bump.
func diurnal(h float64) float64 {
	x := 0.5 - 0.5*math.Cos(2*math.Pi*(h-4)/24)
	ev := math.Exp(-math.Pow((h-20.5)/1.5, 2))
	return 0.35 + 0.6*math.Pow(x, 1.3) + 0.05*ev
}

// dayLevel blends the warm-up and scored day's shapes over the first four
// hours of the scored day, when traffic is lowest, as a real calendar
// effect would.
func (d *Dataset) dayLevel(t time.Time) float64 {
	if t.Before(d.ScoredFrom) || d.DayKind == CondSeasonal {
		return level(t, CondSeasonal)
	}
	w := math.Min(1, t.Sub(d.ScoredFrom).Hours()/4)
	return (1-w)*level(t, CondSeasonal) + w*level(t, d.DayKind)
}

// effect returns the mean multiplier and the extra noise factor for leaf
// l at time t from the anomalies active then.
func (d *Dataset) effect(l leaf, t time.Time) (mult, noise float64, ev *Event) {
	mult, noise = 1, 1
	for i := range d.Events {
		e := &d.Events[i]
		if !e.IsAnomaly || t.Before(e.Start) || !t.Before(e.End) || !inRoot(l, e.Root) {
			continue
		}
		ev = e
		pct := e.EffectPct / 100 / e.Share // change of the affected segments
		switch e.Type {
		case TypeVariance:
			// total sd ×K needs segment sd ×k with k² = (K²−1)/share + 1
			k := e.EffectPct / 100
			noise = math.Sqrt((k*k-1)/e.Share + 1)
		case TypeDrift:
			frac := float64(t.Sub(e.Start)+Step) / float64(e.End.Sub(e.Start))
			mult *= 1 + pct*frac
		default:
			mult *= 1 + pct
		}
	}
	return mult, noise, ev
}

func (d *Dataset) inGap(t time.Time) bool {
	for _, e := range d.Events {
		if e.Type == CondGap && !t.Before(e.Start) && t.Before(e.End) {
			return true
		}
	}
	return false
}

func (d *Dataset) rows(rng *rand.Rand) []Row {
	var out []Row
	for t := d.Start; t.Before(d.End); t = t.Add(Step) {
		if d.inGap(t) {
			continue
		}
		base := OrdersPerMinute * d.dayLevel(t)
		for _, l := range leaves {
			mult, noise, ev := d.effect(l, t)
			lambda := base * l.Share * math.Max(mult, 0)
			// Poisson-like count noise, widened during a variance burst
			orders := math.Max(0, math.Round(lambda+noise*math.Sqrt(lambda)*rng.NormFloat64()))
			// order values vary (cv 0.6), so revenue is noisier than orders
			revenue := math.Max(0, l.AOV*(orders+0.6*math.Sqrt(orders)*rng.NormFloat64()))
			for _, m := range []struct {
				name string
				v    float64
			}{{"revenue", math.Round(revenue*100) / 100}, {"orders", orders}} {
				r := Row{TS: t, Metric: m.name, Value: m.v, Region: l.Region, Channel: l.Channel, Device: l.Device}
				if ev != nil {
					r.IsAnomaly, r.AnomalyID, r.Type, r.Root = true, ev.ID, ev.Type, ev.Root
				}
				out = append(out, r)
			}
		}
	}
	return out
}

// CSVHeader is the dataset's column order.
var CSVHeader = []string{"ts", "metric", "value", "region", "channel", "device", "is_anomaly", "anomaly_id", "anomaly_type", "root_segment"}

// WriteCSV writes rows with CSVHeader.
func WriteCSV(w io.Writer, rows []Row) error {
	bw := bufio.NewWriterSize(w, 1<<16)
	cw := csv.NewWriter(bw)
	if err := cw.Write(CSVHeader); err != nil {
		return err
	}
	rec := make([]string, len(CSVHeader))
	for _, r := range rows {
		rec[0] = r.TS.Format(time.RFC3339)
		rec[1] = r.Metric
		rec[2] = strconv.FormatFloat(r.Value, 'f', -1, 64)
		rec[3], rec[4], rec[5] = r.Region, r.Channel, r.Device
		rec[6] = "0"
		if r.IsAnomaly {
			rec[6] = "1"
		}
		rec[7], rec[8], rec[9] = r.AnomalyID, r.Type, r.Root
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	if err := cw.Error(); err != nil {
		return err
	}
	return bw.Flush()
}

// ReadCSV parses a dataset file written by WriteCSV.
func ReadCSV(r io.Reader) ([]Row, error) {
	cr := csv.NewReader(bufio.NewReaderSize(r, 1<<16))
	cr.ReuseRecord = true
	head, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	if strings.Join(head, ",") != strings.Join(CSVHeader, ",") {
		return nil, fmt.Errorf("header %q, want %q", head, CSVHeader)
	}
	var out []Row
	for line := 2; ; line++ {
		rec, err := cr.Read()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		ts, err := time.Parse(time.RFC3339, rec[0])
		if err != nil {
			return nil, fmt.Errorf("line %d: ts: %w", line, err)
		}
		v, err := strconv.ParseFloat(rec[2], 64)
		if err != nil {
			return nil, fmt.Errorf("line %d: value: %w", line, err)
		}
		if rec[6] != "0" && rec[6] != "1" {
			return nil, fmt.Errorf("line %d: is_anomaly %q", line, rec[6])
		}
		out = append(out, Row{TS: ts, Metric: rec[1], Value: v, Region: rec[3], Channel: rec[4], Device: rec[5],
			IsAnomaly: rec[6] == "1", AnomalyID: rec[7], Type: rec[8], Root: rec[9]})
	}
}

// Manifest describes a generated dataset directory (MANIFEST.json).
type Manifest struct {
	GeneratorVersion string         `json:"generator_version"`
	Command          string         `json:"command"`
	Step             string         `json:"step"`
	Metrics          []string       `json:"metrics"`
	Seeds            []SeedInfo     `json:"seeds"`
	Counts           map[string]any `json:"counts"`
	Notes            []string       `json:"notes"`
}

// SeedInfo is one dataset file in the manifest.
type SeedInfo struct {
	Seed       uint64    `json:"seed"`
	Split      string    `json:"split"`
	DayKind    string    `json:"day_kind"`
	File       string    `json:"file"`
	Rows       int       `json:"rows"`
	SHA256     string    `json:"sha256"`
	Start      time.Time `json:"start"`
	ScoredFrom time.Time `json:"scored_from"`
	End        time.Time `json:"end"`
	Events     []Event   `json:"events"`
}

// FileName is the dataset file of a seed.
func FileName(seed uint64) string { return fmt.Sprintf("seed-%04d.csv", seed) }

// WriteDir generates seeds first…first+n-1 into dir with MANIFEST.json.
func WriteDir(dir string, first uint64, n int, command string) (Manifest, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Manifest{}, err
	}
	m := Manifest{GeneratorVersion: GeneratorVersion, Command: command, Step: Step.String(), Metrics: Metrics,
		Notes: []string{
			"Each file covers two days at one-minute resolution. The first day only warms the detectors up and is not scored.",
			"Labels are windows: every row of an affected segment between an event's start and end has is_anomaly=1 with its anomaly_id, anomaly_type and root_segment (empty when all segments are affected).",
			"Events with is_anomaly=false are conditions the detectors should not alarm on: an ordinary day (seasonal), a weekend, a holiday, and missing-data gaps (no rows at all).",
			"Odd seeds form the tuning split and even seeds the test split.",
			"The CSV files are generated, not committed: kpieval regenerates any that are missing or do not match the sha256 here (the reference was generated on darwin/arm64; other architectures may round the last bit of some values differently).",
		}}
	byType := map[string]int{}
	bySplit := map[string]int{}
	for s := first; s < first+uint64(n); s++ {
		d := Generate(s)
		path := filepath.Join(dir, FileName(s))
		f, err := os.Create(path)
		if err != nil {
			return m, err
		}
		h := sha256.New()
		err = WriteCSV(io.MultiWriter(f, h), d.Rows)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return m, err
		}
		m.Seeds = append(m.Seeds, SeedInfo{Seed: s, Split: d.Split, DayKind: d.DayKind, File: FileName(s), Rows: len(d.Rows),
			SHA256: hex.EncodeToString(h.Sum(nil)), Start: d.Start, ScoredFrom: d.ScoredFrom, End: d.End, Events: d.Events})
		for _, e := range d.Events {
			byType[e.Type]++
			if e.IsAnomaly {
				bySplit[d.Split]++
				if e.Root != "" {
					byType["localized"]++
				}
			}
		}
	}
	m.Counts = map[string]any{"seeds": n, "events_by_type": byType, "anomalies_by_split": bySplit}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	return m, os.WriteFile(filepath.Join(dir, "MANIFEST.json"), append(b, '\n'), 0o644)
}

// ReadManifest loads dir/MANIFEST.json.
func ReadManifest(dir string) (Manifest, error) {
	var m Manifest
	b, err := os.ReadFile(filepath.Join(dir, "MANIFEST.json"))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("MANIFEST.json: %w", err)
	}
	if m.GeneratorVersion != GeneratorVersion {
		return m, fmt.Errorf("MANIFEST.json is from %s, this build generates %s: regenerate with kpigen -mode=eval", m.GeneratorVersion, GeneratorVersion)
	}
	return m, nil
}

// Load returns a seed's rows. A file that is missing, edited or does not
// match the manifest's sha256 is regenerated from its seed and rewritten,
// so a run always scores what the generator produces. match reports
// whether the data is byte-identical to the manifest's reference: on
// another CPU architecture the math library can round the last bit
// differently, which changes some values slightly but not the labels.
func Load(dir string, s SeedInfo) (rows []Row, match bool, err error) {
	path := filepath.Join(dir, s.File)
	if b, err := os.ReadFile(path); err == nil {
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) == s.SHA256 {
			rows, err := ReadCSV(bytes.NewReader(b))
			return rows, err == nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, false, err
	}
	d := Generate(s.Seed)
	var buf bytes.Buffer
	if err := WriteCSV(&buf, d.Rows); err != nil {
		return nil, false, err
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		return nil, false, err
	}
	sum := sha256.Sum256(buf.Bytes())
	return d.Rows, hex.EncodeToString(sum[:]) == s.SHA256, nil
}
