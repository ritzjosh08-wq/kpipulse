package ingest

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Submitter accepts points. *Pipeline implements it.
type Submitter interface {
	Submit(model.Point) error
	SubmitWait(context.Context, model.Point) error
}

// MaxBody is the largest accepted ingest request body.
const MaxBody = 16 << 20

// IngestResult is the JSON response of the ingest endpoint.
type IngestResult struct {
	Accepted int      `json:"accepted"`
	Rejected int      `json:"rejected"`
	Dropped  int      `json:"dropped"`
	Errors   []string `json:"errors,omitempty"` // first 10 validation errors
}

// Handler serves POST /api/ingest with a JSON array or NDJSON body.
//
//	202 {accepted, rejected, errors}  all well-formed (invalid points listed)
//	400 {error: "line N: ..."}         malformed JSON; nothing was queued
//	413                                body larger than MaxBody
//	503 + Retry-After                  queue full; the last "dropped" valid points were not queued
func Handler(sub Submitter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := http.MaxBytesReader(w, r.Body, MaxBody)
		// Parse everything first so a syntax error queues nothing.
		var pts []model.Point
		var res IngestResult
		err := Decode(body, func(p model.Point) error { pts = append(pts, p); return nil }, func(e *LineError) {
			res.Rejected++
			if len(res.Errors) < 10 {
				res.Errors = append(res.Errors, e.Error())
			}
		})
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", fmt.Sprintf("body larger than %d bytes", MaxBody))
			return
		case err != nil:
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		for i, p := range pts {
			if err := sub.Submit(p); err != nil {
				// Stop at the first refusal so the dropped points are
				// exactly the last "dropped" of the batch, and a client can
				// resend that tail without duplicating anything.
				res.Dropped = len(pts) - i
				break
			}
			res.Accepted++
		}
		status := http.StatusAccepted
		if res.Dropped > 0 {
			w.Header().Set("Retry-After", "1")
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, res)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes the API's error shape. The request ID comes from the
// X-Request-ID response header the API's middleware set before this
// handler ran.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	type detail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	writeJSON(w, status, struct {
		Error     detail `json:"error"`
		RequestID string `json:"request_id,omitempty"`
	}{detail{code, msg}, w.Header().Get("X-Request-ID")})
}

// StreamOptions configure ReadStream.
type StreamOptions struct {
	Logger     *slog.Logger
	MinBackoff time.Duration // default 500ms
	MaxBackoff time.Duration // default 30s
	Dial       func(ctx context.Context, network, addr string) (net.Conn, error)
	Client     *http.Client
}

// ReadStream consumes an NDJSON stream from src until ctx is cancelled,
// reconnecting with exponential backoff and jitter. src is
// "tcp://host:port" (raw NDJSON over TCP) or an http(s) URL whose response
// body is an NDJSON stream. Malformed lines are logged and skipped.
func ReadStream(ctx context.Context, src string, sub Submitter, opts StreamOptions) error {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.MinBackoff <= 0 {
		opts.MinBackoff = 500 * time.Millisecond
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = 30 * time.Second
	}
	open, err := opener(src, opts)
	if err != nil {
		return err
	}
	backoff := opts.MinBackoff
	for {
		rc, err := open(ctx)
		if err == nil {
			backoff = opts.MinBackoff
			opts.Logger.Info("stream connected", "src", src)
			err = consume(ctx, rc, sub, opts.Logger)
			rc.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
		opts.Logger.Warn("stream disconnected; reconnecting", "src", src, "err", err, "in", backoff)
		jitter := time.Duration(rand.Int63n(int64(backoff)/2 + 1))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff/2 + jitter):
		}
		if backoff *= 2; backoff > opts.MaxBackoff {
			backoff = opts.MaxBackoff
		}
	}
}

func opener(src string, opts StreamOptions) (func(context.Context) (io.ReadCloser, error), error) {
	switch {
	case strings.HasPrefix(src, "tcp://"):
		addr := strings.TrimPrefix(src, "tcp://")
		dial := opts.Dial
		if dial == nil {
			var d net.Dialer
			dial = d.DialContext
		}
		return func(ctx context.Context) (io.ReadCloser, error) { return dial(ctx, "tcp", addr) }, nil
	case strings.HasPrefix(src, "http://"), strings.HasPrefix(src, "https://"):
		client := opts.Client
		if client == nil {
			client = &http.Client{} // no timeout: the body is a long-lived stream
		}
		return func(ctx context.Context) (io.ReadCloser, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
			if err != nil {
				return nil, err
			}
			resp, err := client.Do(req)
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				return nil, fmt.Errorf("stream %s: %s", src, resp.Status)
			}
			return resp.Body, nil
		}, nil
	}
	return nil, fmt.Errorf("stream source %q: want tcp://host:port or an http(s) URL", src)
}

// consume reads lines until EOF or error, closing rc when ctx ends.
func consume(ctx context.Context, rc io.ReadCloser, sub Submitter, log *slog.Logger) error {
	stop := context.AfterFunc(ctx, func() { rc.Close() })
	defer stop()
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 0, 4096), MaxLine)
	line := 0
	for sc.Scan() {
		line++
		b := sc.Bytes()
		if len(strings.TrimSpace(string(b))) == 0 {
			continue
		}
		p, err := ParsePoint(b)
		if err != nil {
			log.Debug("stream: bad line", "line", line, "err", err)
			continue
		}
		if err := sub.SubmitWait(ctx, p); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}

// ParseSpeed parses a replay speed such as "10x", "10" or "max" (0 = no
// delay between rows).
func ParseSpeed(s string) (float64, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" || s == "max" || s == "0" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(strings.TrimSuffix(s, "x"), 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("speed %q: want e.g. 10x or max", s)
	}
	return v, nil
}

// ReplayStats summarises a replay.
type ReplayStats struct {
	Rows     int
	Rejected int
	First    time.Time
	Last     time.Time
}

// Replay feeds a CSV file into sub, preserving the gaps between rows
// divided by speed (0: as fast as possible). The header must start with
// ts,metric,value; any further columns are dimensions, and empty cells are
// left out. ts is RFC 3339 or unix seconds/milliseconds.
func Replay(ctx context.Context, file string, speed float64, sub Submitter) (ReplayStats, error) {
	f, err := os.Open(file)
	if err != nil {
		return ReplayStats{}, err
	}
	defer f.Close()
	return ReplayCSV(ctx, f, speed, sub)
}

// ReplayCSV is Replay for an io.Reader.
func ReplayCSV(ctx context.Context, r io.Reader, speed float64, sub Submitter) (ReplayStats, error) {
	var st ReplayStats
	cr := csv.NewReader(bufio.NewReaderSize(r, 64<<10))
	cr.ReuseRecord = true
	header, err := cr.Read()
	if err != nil {
		return st, fmt.Errorf("csv header: %w", err)
	}
	if len(header) < 3 || header[0] != "ts" || header[1] != "metric" || header[2] != "value" {
		return st, fmt.Errorf("csv header %v: must start with ts,metric,value", header)
	}
	dims := append([]string(nil), header[3:]...)
	start := time.Now()
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			return st, nil
		}
		if err != nil {
			return st, fmt.Errorf("csv: %w", err)
		}
		st.Rows++
		p, err := csvPoint(rec, dims)
		if err != nil {
			st.Rejected++
			continue
		}
		if st.First.IsZero() {
			st.First = p.TS
		}
		st.Last = p.TS
		if speed > 0 {
			due := start.Add(time.Duration(float64(p.TS.Sub(st.First)) / speed))
			if d := time.Until(due); d > 0 {
				select {
				case <-ctx.Done():
					return st, ctx.Err()
				case <-time.After(d):
				}
			}
		}
		if err := sub.SubmitWait(ctx, p); err != nil {
			return st, err
		}
	}
}

func csvPoint(rec, dims []string) (model.Point, error) {
	var ts time.Time
	if f, err := strconv.ParseFloat(rec[0], 64); err == nil {
		ts = unixToTime(f)
	} else if ts, err = time.Parse(time.RFC3339Nano, rec[0]); err != nil {
		return model.Point{}, fmt.Errorf("ts %q: %w", rec[0], err)
	}
	v, err := strconv.ParseFloat(rec[2], 64)
	if err != nil {
		return model.Point{}, fmt.Errorf("value %q: %w", rec[2], err)
	}
	p := model.Point{Metric: rec[1], TS: ts, Value: v}
	for i, name := range dims {
		if i+3 < len(rec) && rec[i+3] != "" {
			if p.Dims == nil {
				p.Dims = make(map[string]string, len(dims))
			}
			p.Dims[name] = rec[i+3]
		}
	}
	return p, p.Validate()
}
