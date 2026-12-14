package store

import (
	"bufio"
	"context"
	"encoding/gob"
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

// SnapshotVersion is bumped when the snapshot layout changes incompatibly.
const SnapshotVersion = 1

// Snapshot is the gob-encoded checkpoint of everything KPI Pulse learned:
// detector baselines (so a restart does not re-warm), the query store and
// the incidents. Seq is the last WAL record it includes.
type Snapshot struct {
	Version   int
	Seq       uint64
	Taken     time.Time
	Detectors map[string]detect.MetricSnapshot
	Series    map[string][]model.SeriesPoint
	Anomalies []model.Anomaly
	Info      map[string]MetricInfo
	Incidents []model.Incident
}

// Options configure a Store.
type Options struct {
	Dir           string // "" keeps everything in memory only
	History       int    // points kept per metric
	MaxAnomalies  int
	SyncEvery     time.Duration // WAL fsync interval (default 200ms)
	RetentionDays int           // 0 keeps everything
	KeepSnapshots int           // default 2
	Now           func() time.Time
	Logger        *slog.Logger
}

// Store is the memory store plus durability. Appends go to memory and the
// WAL under one lock, so a snapshot's sequence number matches its memory
// contents exactly.
type Store struct {
	*Memory
	opts Options
	mu   sync.Mutex
	wal  *WAL
	seq  uint64 // snapshot sequence the WAL replay starts after
}

// pointRecord is the WAL payload of a closed bucket.
type pointRecord struct {
	Metric string            `json:"metric"`
	Point  model.SeriesPoint `json:"point"`
}

// Open creates the store and loads the latest snapshot (if any) into
// memory. The returned snapshot carries the detector states and incidents
// for the caller to restore; it is nil when there is none. Call Recover
// next to replay the WAL.
func Open(opts Options) (*Store, *Snapshot, error) {
	if opts.History <= 0 {
		opts.History = 2880
	}
	if opts.MaxAnomalies <= 0 {
		opts.MaxAnomalies = 10000
	}
	if opts.SyncEvery <= 0 {
		opts.SyncEvery = 200 * time.Millisecond
	}
	if opts.KeepSnapshots <= 0 {
		opts.KeepSnapshots = 2
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Store{Memory: NewMemory(opts.History, opts.MaxAnomalies), opts: opts}
	if opts.Dir == "" {
		return s, nil, nil
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		return nil, nil, err
	}
	snap, err := loadLatest(opts.Dir)
	if err != nil {
		return nil, nil, err
	}
	if snap != nil {
		s.seq = snap.Seq
		s.Memory.load(snap.Series, snap.Anomalies, snap.Info)
	}
	return s, snap, nil
}

// Durable reports whether the store writes to disk.
func (s *Store) Durable() bool { return s.opts.Dir != "" }

// RecoverStats describes a recovery.
type RecoverStats struct {
	ReplayStats
	Points, Anomalies, Incidents int
}

// Recover replays WAL records written after the loaded snapshot into
// memory, calling onPoint for every bucket (to catch detectors up) and
// onIncident with the latest version of every incident. Then it opens the
// WAL for appending.
func (s *Store) Recover(onPoint func(metric string, p model.SeriesPoint), onIncident func([]model.Incident)) (RecoverStats, error) {
	var st RecoverStats
	if s.opts.Dir == "" {
		return st, nil
	}
	latest := map[string]model.Incident{}
	rs, err := Replay(s.opts.Dir, s.seq, func(r Record) error {
		switch r.Type {
		case RecPoint:
			var pr pointRecord
			if err := json.Unmarshal(r.Data, &pr); err != nil {
				return fmt.Errorf("wal seq %d: %w", r.Seq, err)
			}
			s.Memory.AddPoint(pr.Metric, pr.Point)
			if onPoint != nil {
				onPoint(pr.Metric, pr.Point)
			}
			st.Points++
		case RecAnomaly:
			var a model.Anomaly
			if err := json.Unmarshal(r.Data, &a); err != nil {
				return fmt.Errorf("wal seq %d: %w", r.Seq, err)
			}
			s.Memory.AddAnomaly(a)
			st.Anomalies++
		case RecIncident:
			var in model.Incident
			if err := json.Unmarshal(r.Data, &in); err != nil {
				return fmt.Errorf("wal seq %d: %w", r.Seq, err)
			}
			latest[in.ID] = in
			st.Incidents++
		}
		return nil
	})
	st.ReplayStats = rs
	if err != nil {
		return st, err
	}
	if onIncident != nil && len(latest) > 0 {
		list := make([]model.Incident, 0, len(latest))
		for _, in := range latest {
			list = append(list, in)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		onIncident(list)
	}
	s.wal, err = OpenWAL(s.opts.Dir, rs.LastSeq, s.opts.Now)
	return st, err
}

func (s *Store) append(typ byte, v any) error {
	if s.wal == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.wal.Append(typ, b)
	return err
}

// AppendPoint stores a closed bucket and logs it.
func (s *Store) AppendPoint(metric string, p model.SeriesPoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Memory.AddPoint(metric, p)
	return s.append(RecPoint, pointRecord{metric, p})
}

// AppendAnomaly stores an anomaly and logs it.
func (s *Store) AppendAnomaly(a model.Anomaly) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Memory.AddAnomaly(a)
	return s.append(RecAnomaly, a)
}

// AppendIncident logs a new version of an incident (incidents live in the
// alert manager; the log lets them survive a restart).
func (s *Store) AppendIncident(in model.Incident) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.append(RecIncident, in)
}

// Gather collects the parts of a snapshot that live outside the store.
type Gather func(ctx context.Context) (map[string]detect.MetricSnapshot, []model.Incident, error)

// Checkpoint writes a snapshot atomically (temp file, fsync, rename) and
// deletes all but the newest KeepSnapshots. The store's part is taken
// under the append lock so it matches the WAL sequence exactly; detector
// states gathered afterwards may be slightly ahead, which recovery handles
// (detectors skip buckets they have already seen).
func (s *Store) Checkpoint(ctx context.Context, gather Gather) (string, error) {
	if s.opts.Dir == "" || s.wal == nil {
		return "", nil
	}
	s.mu.Lock()
	if err := s.wal.Sync(); err != nil {
		s.mu.Unlock()
		return "", err
	}
	snap := Snapshot{Version: SnapshotVersion, Seq: s.wal.Seq(), Taken: s.opts.Now().UTC()}
	snap.Series, snap.Anomalies, snap.Info = s.Memory.dump()
	s.mu.Unlock()
	var err error
	if snap.Detectors, snap.Incidents, err = gather(ctx); err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	path := filepath.Join(s.opts.Dir, fmt.Sprintf("snapshot-%020d.gob", snap.Seq))
	if err := writeAtomic(path, func(w io.Writer) error { return gob.NewEncoder(w).Encode(&snap) }); err != nil {
		return "", err
	}
	s.mu.Lock()
	s.seq = snap.Seq
	s.mu.Unlock()
	return path, s.pruneSnapshots()
}

func writeAtomic(path string, write func(io.Writer) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-snapshot-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	bw := bufio.NewWriterSize(tmp, 256<<10)
	if err := write(bw); err != nil {
		tmp.Close()
		return err
	}
	if err := bw.Flush(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil { // persist the rename
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func snapshots(dir string) ([]string, error) {
	m, err := filepath.Glob(filepath.Join(dir, "snapshot-*.gob"))
	sort.Strings(m) // zero-padded sequence: lexical order is numeric order
	return m, err
}

func (s *Store) pruneSnapshots() error {
	all, err := snapshots(s.opts.Dir)
	if err != nil {
		return err
	}
	for len(all) > s.opts.KeepSnapshots {
		if err := os.Remove(all[0]); err != nil {
			return err
		}
		all = all[1:]
	}
	return nil
}

// loadLatest decodes the newest readable snapshot. A damaged newest file
// (e.g. disk full while writing) falls back to the previous one.
func loadLatest(dir string) (*Snapshot, error) {
	all, err := snapshots(dir)
	if err != nil {
		return nil, err
	}
	var errs []error
	for i := len(all) - 1; i >= 0; i-- {
		snap, err := loadSnapshot(all[i])
		if err == nil {
			return snap, nil
		}
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("no readable snapshot: %w", errors.Join(errs...))
	}
	return nil, nil
}

func loadSnapshot(path string) (*Snapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var snap Snapshot
	if err := gob.NewDecoder(bufio.NewReader(f)).Decode(&snap); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	if snap.Version != SnapshotVersion {
		return nil, fmt.Errorf("%s: snapshot version %d, want %d", filepath.Base(path), snap.Version, SnapshotVersion)
	}
	name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "snapshot-"), ".gob")
	if seq, err := strconv.ParseUint(name, 10, 64); err != nil || seq != snap.Seq {
		return nil, fmt.Errorf("%s: name does not match sequence %d", filepath.Base(path), snap.Seq)
	}
	return &snap, nil
}

// Run syncs the WAL every SyncEvery and applies retention once an hour
// until ctx is done.
func (s *Store) Run(ctx context.Context) {
	if s.wal == nil {
		<-ctx.Done()
		return
	}
	sync := time.NewTicker(s.opts.SyncEvery)
	defer sync.Stop()
	retain := time.NewTicker(time.Hour)
	defer retain.Stop()
	s.applyRetention()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sync.C:
			if err := s.wal.Sync(); err != nil {
				s.opts.Logger.Error("wal sync failed", "err", err)
			}
		case <-retain.C:
			s.applyRetention()
		}
	}
}

// applyRetention deletes WAL segments and anomalies older than the
// retention period. Segments are only deleted once a snapshot covers them.
func (s *Store) applyRetention() {
	if s.opts.RetentionDays <= 0 {
		return
	}
	cutoff := s.opts.Now().Add(-time.Duration(s.opts.RetentionDays) * 24 * time.Hour)
	s.mu.Lock()
	covered := s.seq > 0
	s.mu.Unlock()
	if covered {
		removed, err := s.wal.Retain(cutoff)
		if err != nil {
			s.opts.Logger.Error("retention failed", "err", err)
		} else if len(removed) > 0 {
			s.opts.Logger.Info("retention: deleted wal segments", "files", removed)
		}
	}
	s.Memory.pruneBefore(cutoff)
}

// Close syncs and closes the WAL.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wal == nil {
		return nil
	}
	return s.wal.Close()
}
