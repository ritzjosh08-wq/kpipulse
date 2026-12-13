// Package store keeps KPI Pulse's state: an in-memory query store (series,
// anomalies) backed by an append-only write-ahead log with one segment file
// per day and periodic gob snapshots.
//
// WAL record format (little endian):
//
//	[4 bytes length n][4 bytes CRC32-C of the next n bytes][1 byte type][8 bytes seq][n-9 bytes JSON]
//
// A crash can leave a torn record at the very end of the newest segment;
// recovery truncates it. A bad record anywhere else is corruption and is
// reported, never silently skipped.
package store

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Record types.
const (
	RecPoint    byte = 1
	RecAnomaly  byte = 2
	RecIncident byte = 3
)

// ErrCorrupt reports a damaged record that is not the torn tail of the log.
var ErrCorrupt = errors.New("wal: corrupt record")

// MaxRecord bounds a record's size; larger lengths are corruption.
const MaxRecord = 16 << 20

const headerLen = 8 // length + crc

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Record is one WAL entry.
type Record struct {
	Type byte
	Seq  uint64
	Data []byte
}

// WAL is an append-only log split into daily segment files
// wal-YYYYMMDD.log. Appends are buffered; Sync (called by a background
// loop or Close) flushes and fsyncs, so durability is bounded by the sync
// interval rather than paid per record.
type WAL struct {
	mu    sync.Mutex
	dir   string
	f     *os.File
	bw    *bufio.Writer
	day   string
	seq   uint64
	dirty bool
	now   func() time.Time
	buf   []byte
}

// OpenWAL opens the log in dir for appending; seq continues after last.
func OpenWAL(dir string, last uint64, now func() time.Time) (*WAL, error) {
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &WAL{dir: dir, seq: last, now: now}, nil
}

// Seq returns the sequence number of the last appended record.
func (w *WAL) Seq() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq
}

func segmentName(day string) string { return "wal-" + day + ".log" }

func (w *WAL) rotate() error {
	day := w.now().UTC().Format("20060102")
	if w.f != nil && day == w.day {
		return nil
	}
	if w.f != nil {
		if err := w.syncLocked(); err != nil {
			return err
		}
		if err := w.f.Close(); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(filepath.Join(w.dir, segmentName(day)), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	w.f, w.day = f, day
	w.bw = bufio.NewWriterSize(f, 64<<10)
	return nil
}

// Append writes one record and returns its sequence number.
func (w *WAL) Append(typ byte, data []byte) (uint64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.rotate(); err != nil {
		return 0, err
	}
	w.seq++
	n := 1 + 8 + len(data)
	if n > MaxRecord {
		return 0, fmt.Errorf("wal: record of %d bytes exceeds %d", n, MaxRecord)
	}
	w.buf = w.buf[:0]
	w.buf = binary.LittleEndian.AppendUint32(w.buf, uint32(n))
	w.buf = binary.LittleEndian.AppendUint32(w.buf, 0) // crc placeholder
	w.buf = append(w.buf, typ)
	w.buf = binary.LittleEndian.AppendUint64(w.buf, w.seq)
	w.buf = append(w.buf, data...)
	binary.LittleEndian.PutUint32(w.buf[4:], crc32.Checksum(w.buf[headerLen:], castagnoli))
	if _, err := w.bw.Write(w.buf); err != nil {
		return 0, err
	}
	w.dirty = true
	return w.seq, nil
}

// Sync flushes buffered records and fsyncs the segment.
func (w *WAL) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.syncLocked()
}

func (w *WAL) syncLocked() error {
	if w.f == nil || !w.dirty {
		return nil
	}
	if err := w.bw.Flush(); err != nil {
		return err
	}
	w.dirty = false
	return w.f.Sync()
}

// Close syncs and closes the current segment.
func (w *WAL) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.syncLocked()
	if cerr := w.f.Close(); err == nil {
		err = cerr
	}
	w.f = nil
	return err
}

// Segments lists the segment files in dir, oldest first.
func Segments(dir string) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "wal-*.log"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	return matches, nil
}

// ReplayStats describes a replay.
type ReplayStats struct {
	Records   int
	Skipped   int // at or before the snapshot sequence
	Truncated int64
	LastSeq   uint64
}

// Replay reads every record with Seq > after, in order, and calls fn. A
// torn record at the end of the newest segment is truncated away; damage
// elsewhere returns an error wrapping ErrCorrupt.
func Replay(dir string, after uint64, fn func(Record) error) (ReplayStats, error) {
	var st ReplayStats
	st.LastSeq = after
	segs, err := Segments(dir)
	if err != nil {
		return st, err
	}
	for i, path := range segs {
		last := i == len(segs)-1
		if err := replaySegment(path, last, after, fn, &st); err != nil {
			return st, err
		}
	}
	return st, nil
}

func replaySegment(path string, last bool, after uint64, fn func(Record) error, st *ReplayStats) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	var off int64
	hdr := make([]byte, headerLen)
	var body []byte
	for {
		rec, n, err := readRecord(r, hdr, &body)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			// Damage is a torn tail (a crash mid-append) only if it is in the
			// newest segment and no valid record follows it. Anything else is
			// corruption that must not be skipped silently.
			torn := false
			if last {
				var serr error
				if torn, serr = noValidRecordAfter(path, off); serr != nil {
					return serr
				}
			}
			if !torn {
				return fmt.Errorf("%s at offset %d: %w", filepath.Base(path), off, err)
			}
			info, serr := f.Stat()
			if serr != nil {
				return serr
			}
			if terr := f.Truncate(off); terr != nil {
				return terr
			}
			st.Truncated = info.Size() - off
			return nil
		}
		off += n
		if rec.Seq <= after {
			st.Skipped++
			continue
		}
		if rec.Seq <= st.LastSeq {
			return fmt.Errorf("%s at offset %d: sequence %d after %d: %w", filepath.Base(path), off, rec.Seq, st.LastSeq, ErrCorrupt)
		}
		st.LastSeq = rec.Seq
		st.Records++
		if err := fn(rec); err != nil {
			return err
		}
	}
}

// noValidRecordAfter scans the file from just after off for any position
// that holds a complete record with a matching checksum.
func noValidRecordAfter(path string, off int64) (bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	for i := off + 1; i+headerLen+9 <= int64(len(b)); i++ {
		n := int64(binary.LittleEndian.Uint32(b[i:]))
		if n < 9 || n > MaxRecord || i+headerLen+n > int64(len(b)) {
			continue
		}
		if crc32.Checksum(b[i+headerLen:i+headerLen+n], castagnoli) == binary.LittleEndian.Uint32(b[i+4:]) {
			return false, nil
		}
	}
	return true, nil
}

func readRecord(r *bufio.Reader, hdr []byte, body *[]byte) (Record, int64, error) {
	if _, err := io.ReadFull(r, hdr); err != nil {
		if err == io.EOF {
			return Record{}, 0, io.EOF
		}
		return Record{}, 0, fmt.Errorf("short header: %w", ErrCorrupt)
	}
	n := binary.LittleEndian.Uint32(hdr)
	sum := binary.LittleEndian.Uint32(hdr[4:])
	if n < 9 || n > MaxRecord {
		return Record{}, 0, fmt.Errorf("bad length %d: %w", n, ErrCorrupt)
	}
	if cap(*body) < int(n) {
		*body = make([]byte, n)
	}
	b := (*body)[:n]
	if _, err := io.ReadFull(r, b); err != nil {
		return Record{}, 0, fmt.Errorf("short record: %w", ErrCorrupt)
	}
	if crc32.Checksum(b, castagnoli) != sum {
		return Record{}, 0, fmt.Errorf("checksum mismatch: %w", ErrCorrupt)
	}
	rec := Record{Type: b[0], Seq: binary.LittleEndian.Uint64(b[1:9]), Data: append([]byte(nil), b[9:]...)}
	return rec, int64(headerLen) + int64(n), nil
}

// Retain deletes segments for days before cutoff and returns their names.
// The segment being written is never deleted.
func (w *WAL) Retain(cutoff time.Time) ([]string, error) {
	w.mu.Lock()
	current := w.day
	w.mu.Unlock()
	segs, err := Segments(w.dir)
	if err != nil {
		return nil, err
	}
	limit := cutoff.UTC().Format("20060102")
	var removed []string
	for _, p := range segs {
		day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "wal-"), ".log")
		if day >= limit || day == current {
			continue
		}
		if err := os.Remove(p); err != nil {
			return removed, err
		}
		removed = append(removed, filepath.Base(p))
	}
	return removed, nil
}
