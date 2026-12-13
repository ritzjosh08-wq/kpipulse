package ingest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// MaxLine is the longest accepted NDJSON line.
const MaxLine = 64 << 10

// LineError reports a malformed record and its 1-based line (NDJSON) or
// element (JSON array) number.
type LineError struct {
	Line int
	Err  error
}

// Error implements error.
func (e *LineError) Error() string { return fmt.Sprintf("line %d: %v", e.Line, e.Err) }

// Unwrap returns the underlying error.
func (e *LineError) Unwrap() error { return e.Err }

// wirePoint is the JSON shape of a point. ts accepts RFC 3339 strings or
// unix seconds / milliseconds as numbers.
type wirePoint struct {
	Metric string            `json:"metric"`
	TS     wireTime          `json:"ts"`
	Value  *float64          `json:"value"`
	Dims   map[string]string `json:"dims"`
}

type wireTime time.Time

// UnmarshalJSON accepts "2026-01-02T15:04:05Z", 1767366245 or 1767366245123.
func (t *wireTime) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return fmt.Errorf("ts: %w", err)
		}
		*t = wireTime(v)
		return nil
	}
	f, err := strconv.ParseFloat(string(b), 64)
	if err != nil {
		return fmt.Errorf("ts: want RFC 3339 or unix time, got %s", b)
	}
	*t = wireTime(unixToTime(f))
	return nil
}

// unixToTime treats values above 1e11 as milliseconds (1e11 s is year 5138).
func unixToTime(f float64) time.Time {
	if math.Abs(f) > 1e11 {
		return time.UnixMilli(int64(f)).UTC()
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC()
}

func (w *wirePoint) point() (model.Point, error) {
	if w.Value == nil {
		return model.Point{}, errors.New("value is required")
	}
	p := model.Point{Metric: w.Metric, TS: time.Time(w.TS), Value: *w.Value, Dims: w.Dims}
	return p, p.Validate()
}

// ParsePoint decodes and validates one JSON object.
func ParsePoint(b []byte) (model.Point, error) {
	var w wirePoint
	if err := unmarshalPoint(&fastParser{}, b, &w); err != nil {
		return model.Point{}, fmt.Errorf("invalid JSON: %w", err)
	}
	return w.point()
}

// unmarshalPoint tries the allocation-light fast path and falls back to
// encoding/json for anything else.
func unmarshalPoint(f *fastParser, b []byte, w *wirePoint) error {
	if f.parse(b, w) {
		return nil
	}
	*w = wirePoint{}
	return json.Unmarshal(b, w)
}

// Decode reads a body that is either a JSON array of points or NDJSON, and
// calls fn for every point. Syntax errors stop decoding and are returned as
// *LineError. Validation errors are passed to fn's caller via bad, which may
// be nil to ignore them; decoding continues.
func Decode(r io.Reader, fn func(model.Point) error, bad func(*LineError)) error {
	br := bufio.NewReaderSize(r, 32<<10)
	first, err := peekNonSpace(br)
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	if first == '[' {
		return decodeArray(br, fn, bad)
	}
	return DecodeNDJSON(br, fn, bad)
}

func peekNonSpace(br *bufio.Reader) (byte, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		}
		return b, br.UnreadByte()
	}
}

func decodeArray(r io.Reader, fn func(model.Point) error, bad func(*LineError)) error {
	var ws []json.RawMessage
	if err := json.NewDecoder(r).Decode(&ws); err != nil {
		return &LineError{Line: 1, Err: fmt.Errorf("invalid JSON array: %w", err)}
	}
	f := fastParser{intern: map[string]string{}}
	for i, raw := range ws {
		var w wirePoint
		if err := unmarshalPoint(&f, raw, &w); err != nil {
			return &LineError{Line: i + 1, Err: fmt.Errorf("invalid JSON: %w", err)}
		}
		p, err := w.point()
		if err != nil {
			if bad != nil {
				bad(&LineError{Line: i + 1, Err: err})
			}
			continue
		}
		if err := fn(p); err != nil {
			return err
		}
	}
	return nil
}

// DecodeNDJSON reads one JSON object per line. Blank lines are skipped.
// Malformed JSON stops decoding with a *LineError; points that parse but
// fail validation are reported to bad and skipped.
func DecodeNDJSON(r io.Reader, fn func(model.Point) error, bad func(*LineError)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), MaxLine)
	line := 0
	var w wirePoint
	f := fastParser{intern: map[string]string{}}
	for sc.Scan() {
		line++
		b := bytes.TrimSpace(sc.Bytes())
		if len(b) == 0 {
			continue
		}
		if err := unmarshalPoint(&f, b, &w); err != nil {
			return &LineError{Line: line, Err: fmt.Errorf("invalid JSON: %w", err)}
		}
		p, err := w.point()
		if err != nil {
			if bad != nil {
				bad(&LineError{Line: line, Err: err})
			}
			continue
		}
		if err := fn(p); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return &LineError{Line: line + 1, Err: fmt.Errorf("line longer than %d bytes", MaxLine)}
		}
		return err
	}
	return nil
}
