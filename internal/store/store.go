// Package store keeps recent results in memory for the API and makes them
// durable with an append-only JSON-lines write-ahead log (WAL) plus
// periodic snapshots.
//
// Every change is appended to wal.jsonl before it is visible. Appends are
// buffered and fsync'ed in batches (every SyncInterval) so that ingest is
// not bound by disk latency; at most one interval of results can be lost
// on a crash. Every SnapshotEvery buckets the full state is written to
// snapshot.json (via a temp file and rename, so it is atomic) and the WAL
// is truncated. Recovery loads the snapshot, replays the WAL, and
// tolerates a torn final line from a crash mid-write.
package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// File names inside the data directory.
const (
	walFile      = "wal.jsonl"
	snapshotFile = "snapshot.json"
)

// Default limits.
const (
	DefaultHistory       = 1440
	DefaultMaxAnomalies  = 500
	DefaultMaxIncidents  = 1000
	DefaultSyncInterval  = 200 * time.Millisecond
	DefaultSnapshotEvery = 500
)

// ErrCorrupt is returned when a WAL record other than the last is invalid.
var ErrCorrupt = errors.New("store: corrupt write-ahead log")

// Options configure a Store. Zero values select the defaults; an empty Dir
// keeps everything in memory only.
type Options struct {
	Dir           string
	History       int           // points kept per KPI
	MaxAnomalies  int           // most recent anomalies kept
	MaxIncidents  int           // incidents kept (active ones are never evicted)
	SyncInterval  time.Duration // fsync batching interval
	SnapshotEvery int           // buckets between snapshots
	Logger        *slog.Logger
}

// record is one WAL line. Exactly one payload field is set.
type record struct {
	Bucket      *model.BucketResult       `json:"b,omitempty"`
	Incident    *model.Incident           `json:"i,omitempty"`
	Calibration []detect.CalibrationStats `json:"c,omitempty"`
}

// snapshot is the full persisted state.
type snapshot struct {
	Points      map[string][]model.Point  `json:"points"`
	Anomalies   []model.Anomaly           `json:"anomalies"`
	Incidents   []model.Incident          `json:"incidents"`
	Calibration []detect.CalibrationStats `json:"calibration"`
}

// Store is safe for concurrent use: many readers (HTTP handlers) and one
// writer (the pipeline) synchronised by an RWMutex.
type Store struct {
	opts Options
	log  *slog.Logger

	mu          sync.RWMutex
	kpis        []model.KPIInfo
	points      map[string]*ring
	anomalies   []model.Anomaly
	incidents   map[string]model.Incident
	calibration []detect.CalibrationStats
	sinceSnap   int

	wmu    sync.Mutex // guards the WAL writer
	wal    *os.File
	w      *bufio.Writer
	dirty  bool
	done   chan struct{}
	closed sync.WaitGroup
}

// New returns an in-memory store keeping history points per KPI.
func New(history int) *Store {
	s, _ := Open(Options{History: history}) // cannot fail without a Dir
	return s
}

// Open creates a store. With a Dir it recovers previous state from disk
// and starts the background fsync loop; call Close to stop it.
func Open(o Options) (*Store, error) {
	o.History = orDefault(o.History, DefaultHistory)
	o.MaxAnomalies = orDefault(o.MaxAnomalies, DefaultMaxAnomalies)
	o.MaxIncidents = orDefault(o.MaxIncidents, DefaultMaxIncidents)
	o.SnapshotEvery = orDefault(o.SnapshotEvery, DefaultSnapshotEvery)
	if o.SyncInterval <= 0 {
		o.SyncInterval = DefaultSyncInterval
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Store{opts: o, log: log, points: map[string]*ring{}, incidents: map[string]model.Incident{}}
	if o.Dir == "" {
		return s, nil
	}
	if err := os.MkdirAll(o.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("store: create data dir: %w", err)
	}
	if err := s.recover(); err != nil {
		return nil, err
	}
	s.done = make(chan struct{})
	s.closed.Add(1)
	go s.syncLoop()
	return s, nil
}

func orDefault(v, d int) int {
	if v <= 0 {
		return d
	}
	return v
}

// Persistent reports whether the store writes to disk.
func (s *Store) Persistent() bool { return s.opts.Dir != "" }

// SetKPIs sets the KPI definitions reported by KPIs. History of KPIs that
// still exist is kept.
func (s *Store) SetKPIs(kpis []model.KPIInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kpis = append([]model.KPIInfo(nil), kpis...)
}

// ApplyBucket records one bucket result (points, anomalies and changed
// incidents) and logs it to the WAL.
func (s *Store) ApplyBucket(br model.BucketResult) error {
	s.mu.Lock()
	s.applyBucket(br)
	s.sinceSnap++
	snap := s.opts.Dir != "" && s.sinceSnap >= s.opts.SnapshotEvery
	s.mu.Unlock()
	if err := s.append(record{Bucket: &br}); err != nil {
		return err
	}
	if snap {
		return s.Snapshot()
	}
	return nil
}

// PutIncident stores a changed incident (e.g. after acknowledge).
func (s *Store) PutIncident(inc model.Incident) error {
	s.mu.Lock()
	s.putIncident(inc)
	s.mu.Unlock()
	return s.append(record{Incident: &inc})
}

// PutCalibration stores the calibrator state.
func (s *Store) PutCalibration(stats []detect.CalibrationStats) error {
	s.mu.Lock()
	s.calibration = append([]detect.CalibrationStats(nil), stats...)
	s.mu.Unlock()
	return s.append(record{Calibration: stats})
}

// Calibration returns the last stored calibrator state.
func (s *Store) Calibration() []detect.CalibrationStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]detect.CalibrationStats(nil), s.calibration...)
}

func (s *Store) applyBucket(br model.BucketResult) {
	for name, p := range br.Points {
		r, ok := s.points[name]
		if !ok {
			r = newRing(s.opts.History)
			s.points[name] = r
		}
		r.push(p)
	}
	s.anomalies = append(s.anomalies, br.Anomalies...)
	if over := len(s.anomalies) - s.opts.MaxAnomalies; over > 0 {
		s.anomalies = append(s.anomalies[:0:0], s.anomalies[over:]...)
	}
	for _, inc := range br.Incidents {
		s.putIncident(inc)
	}
}

func (s *Store) putIncident(inc model.Incident) {
	s.incidents[inc.ID] = inc
	if len(s.incidents) <= s.opts.MaxIncidents {
		return
	}
	// Evict the oldest finished incident.
	var oldest string
	for id, i := range s.incidents {
		if !i.Active() && (oldest == "" || i.End.Before(s.incidents[oldest].End)) {
			oldest = id
		}
	}
	if oldest != "" {
		delete(s.incidents, oldest)
	}
}

// ------------------------------------------------------------------ reads

// KPIs returns every KPI with its points in [from, to) (zero times mean
// unbounded), keeping at most the last n (n <= 0 means all).
func (s *Store) KPIs(n int, from, to time.Time) []model.KPISeries {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.KPISeries, 0, len(s.kpis))
	for _, k := range s.kpis {
		out = append(out, s.series(k, n, from, to))
	}
	return out
}

// KPI returns one KPI's series, like KPIs.
func (s *Store) KPI(name string, n int, from, to time.Time) (model.KPISeries, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, k := range s.kpis {
		if k.Name == name {
			return s.series(k, n, from, to), true
		}
	}
	return model.KPISeries{}, false
}

func (s *Store) series(k model.KPIInfo, n int, from, to time.Time) model.KPISeries {
	var pts []model.Point
	if r := s.points[k.Name]; r != nil {
		pts = r.slice(from, to)
	}
	if n > 0 && len(pts) > n {
		pts = pts[len(pts)-n:]
	}
	if pts == nil {
		pts = []model.Point{}
	}
	return model.KPISeries{KPIInfo: k, Points: pts}
}

// AnomalyQuery filters Anomalies.
type AnomalyQuery struct {
	Limit       int    // <= 0 means all
	KPI         string // exact KPI name, "" for all
	MinSeverity string // minor, major or critical; "" for all
}

// Anomalies returns matching anomalies, newest first.
func (s *Store) Anomalies(q AnomalyQuery) []model.Anomaly {
	s.mu.RLock()
	defer s.mu.RUnlock()
	minRank := model.SeverityRank(q.MinSeverity)
	out := []model.Anomaly{}
	for i := len(s.anomalies) - 1; i >= 0; i-- {
		a := s.anomalies[i]
		if (q.KPI != "" && a.KPI != q.KPI) || model.SeverityRank(a.Severity) < minRank {
			continue
		}
		out = append(out, a)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out
}

// Incidents returns incidents with the given status ("" for all; "active"
// for open and acknowledged): active first, then most recent first.
func (s *Store) Incidents(status string) []model.Incident {
	s.mu.RLock()
	out := make([]model.Incident, 0, len(s.incidents))
	for _, inc := range s.incidents {
		if status == "" || inc.Status == status || (status == "active" && inc.Active()) {
			out = append(out, inc)
		}
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		ai, aj := out[i].Active(), out[j].Active()
		if ai != aj {
			return ai
		}
		if !out[i].Start.Equal(out[j].Start) {
			return out[i].Start.After(out[j].Start)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// Incident returns one incident by ID.
func (s *Store) Incident(id string) (model.Incident, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	inc, ok := s.incidents[id]
	return inc, ok
}

// MaxSeq returns the highest numeric suffix of stored anomaly IDs
// ("A000123") and incident IDs ("INC-0042"), so IDs stay unique across
// restarts.
func (s *Store) MaxSeq() (anomaly, incident int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.anomalies {
		anomaly = max(anomaly, suffix(a.ID))
	}
	for id := range s.incidents {
		incident = max(incident, suffix(id))
	}
	return anomaly, incident
}

func suffix(id string) int {
	i := strings.LastIndexFunc(id, func(r rune) bool { return r < '0' || r > '9' })
	n, _ := strconv.Atoi(id[i+1:])
	return n
}

// ------------------------------------------------------------ persistence

func (s *Store) append(r record) error {
	if s.opts.Dir == "" {
		return nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("store: encode record: %w", err)
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.w == nil {
		return errors.New("store: closed")
	}
	b = append(b, '\n')
	if _, err := s.w.Write(b); err != nil {
		return fmt.Errorf("store: write wal: %w", err)
	}
	s.dirty = true
	return nil
}

// Sync flushes buffered WAL records and fsyncs the file.
func (s *Store) Sync() error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return s.syncLocked()
}

func (s *Store) syncLocked() error {
	if s.w == nil || !s.dirty {
		return nil
	}
	if err := s.w.Flush(); err != nil {
		return fmt.Errorf("store: flush wal: %w", err)
	}
	if err := s.wal.Sync(); err != nil {
		return fmt.Errorf("store: fsync wal: %w", err)
	}
	s.dirty = false
	return nil
}

func (s *Store) syncLoop() {
	defer s.closed.Done()
	t := time.NewTicker(s.opts.SyncInterval)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			if err := s.Sync(); err != nil {
				s.log.Error("wal sync failed", "err", err)
			}
		}
	}
}

// Snapshot writes the full state atomically and truncates the WAL.
func (s *Store) Snapshot() error {
	if s.opts.Dir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wmu.Lock()
	defer s.wmu.Unlock()

	snap := snapshot{Points: map[string][]model.Point{}, Anomalies: s.anomalies, Calibration: s.calibration}
	for name, r := range s.points {
		snap.Points[name] = r.slice(time.Time{}, time.Time{})
	}
	for _, inc := range s.incidents {
		snap.Incidents = append(snap.Incidents, inc)
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("store: encode snapshot: %w", err)
	}
	tmp := filepath.Join(s.opts.Dir, snapshotFile+".tmp")
	if err := writeFileSync(tmp, b); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.opts.Dir, snapshotFile)); err != nil {
		return fmt.Errorf("store: install snapshot: %w", err)
	}
	// Everything is in the snapshot now; start a fresh WAL.
	if s.wal != nil {
		_ = s.wal.Close()
	}
	if err := s.openWAL(os.O_TRUNC); err != nil {
		return err
	}
	s.sinceSnap = 0
	return nil
}

func writeFileSync(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("store: create %s: %w", filepath.Base(path), err)
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return fmt.Errorf("store: write %s: %w", filepath.Base(path), err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("store: fsync %s: %w", filepath.Base(path), err)
	}
	return f.Close()
}

func (s *Store) openWAL(flag int) error {
	f, err := os.OpenFile(filepath.Join(s.opts.Dir, walFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND|flag, 0o640)
	if err != nil {
		return fmt.Errorf("store: open wal: %w", err)
	}
	s.wal, s.w, s.dirty = f, bufio.NewWriterSize(f, 64<<10), false
	return nil
}

// recover loads the snapshot and replays the WAL.
func (s *Store) recover() error {
	if b, err := os.ReadFile(filepath.Join(s.opts.Dir, snapshotFile)); err == nil {
		var snap snapshot
		if err := json.Unmarshal(b, &snap); err != nil {
			return fmt.Errorf("store: decode snapshot: %w", err)
		}
		for name, pts := range snap.Points {
			r := newRing(s.opts.History)
			for _, p := range pts {
				r.push(p)
			}
			s.points[name] = r
		}
		s.anomalies = snap.Anomalies
		for _, inc := range snap.Incidents {
			s.incidents[inc.ID] = inc
		}
		s.calibration = snap.Calibration
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: read snapshot: %w", err)
	}

	path := filepath.Join(s.opts.Dir, walFile)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: read wal: %w", err)
	}
	good, replayed := 0, 0
	for line := 1; len(data[good:]) > 0; line++ {
		rest := data[good:]
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			s.log.Warn("discarding torn final wal record", "line", line, "bytes", len(rest))
			break
		}
		var r record
		if err := json.Unmarshal(rest[:nl], &r); err != nil {
			if good+nl+1 == len(data) {
				s.log.Warn("discarding corrupt final wal record", "line", line, "err", err)
				break
			}
			return fmt.Errorf("%w: line %d: %v", ErrCorrupt, line, err)
		}
		switch {
		case r.Bucket != nil:
			s.applyBucket(*r.Bucket)
			s.sinceSnap++
		case r.Incident != nil:
			s.putIncident(*r.Incident)
		case r.Calibration != nil:
			s.calibration = r.Calibration
		}
		good += nl + 1
		replayed++
	}
	if good < len(data) {
		if err := os.Truncate(path, int64(good)); err != nil {
			return fmt.Errorf("store: truncate torn wal: %w", err)
		}
	}
	if replayed > 0 {
		s.log.Info("recovered from wal", "records", replayed)
	}
	return s.openWAL(0)
}

// Close flushes the WAL, writes a final snapshot and stops background work.
func (s *Store) Close() error {
	if s.opts.Dir == "" || s.done == nil {
		return nil
	}
	close(s.done)
	s.closed.Wait()
	s.done = nil
	err := s.Snapshot()
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.wal != nil {
		err = errors.Join(err, s.syncLocked(), s.wal.Close())
		s.wal, s.w = nil, nil
	}
	return err
}

// ring is a fixed-capacity circular buffer of points.
type ring struct {
	buf   []model.Point
	start int
	n     int
}

func newRing(capacity int) *ring { return &ring{buf: make([]model.Point, max(capacity, 1))} }

func (r *ring) push(p model.Point) {
	if r.n < len(r.buf) {
		r.buf[(r.start+r.n)%len(r.buf)] = p
		r.n++
		return
	}
	r.buf[r.start] = p
	r.start = (r.start + 1) % len(r.buf)
}

// slice copies points with from <= t < to (zero bounds are open).
func (r *ring) slice(from, to time.Time) []model.Point {
	out := make([]model.Point, 0, r.n)
	for i := 0; i < r.n; i++ {
		p := r.buf[(r.start+i)%len(r.buf)]
		if (!from.IsZero() && p.Time.Before(from)) || (!to.IsZero() && !p.Time.Before(to)) {
			continue
		}
		out = append(out, p)
	}
	return out
}
