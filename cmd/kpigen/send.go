package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Sender posts NDJSON batches to kpipulse's ingest endpoint.
type Sender struct {
	URL    string // base URL, e.g. http://localhost:8080
	Token  string
	Client *http.Client
	// Retry resends the dropped tail of a batch after a 503 until it is
	// accepted (backfill and demo). Without it, drops are only counted
	// (load test).
	Retry bool

	Accepted, Rejected, Dropped, Requests, Failures atomic.Uint64
}

type ingestResult struct {
	Accepted int      `json:"accepted"`
	Rejected int      `json:"rejected"`
	Dropped  int      `json:"dropped"`
	Errors   []string `json:"errors"`
}

// AppendNDJSON appends p as one NDJSON line (the canonical shape kpipulse
// parses on its fast path).
func AppendNDJSON(b []byte, p model.Point) []byte {
	b = append(b, `{"metric":`...)
	b = strconv.AppendQuote(b, p.Metric)
	b = append(b, `,"ts":`...)
	b = strconv.AppendInt(b, p.TS.UnixMilli(), 10)
	b = append(b, `,"value":`...)
	b = strconv.AppendFloat(b, p.Value, 'g', -1, 64)
	if len(p.Dims) > 0 {
		b = append(b, `,"dims":{`...)
		first := true
		for k, v := range p.Dims {
			if !first {
				b = append(b, ',')
			}
			first = false
			b = strconv.AppendQuote(b, k)
			b = append(b, ':')
			b = strconv.AppendQuote(b, v)
		}
		b = append(b, '}')
	}
	return append(b, "}\n"...)
}

// Send posts pts, retrying a dropped tail when Retry is set.
func (s *Sender) Send(ctx context.Context, pts []model.Point) error {
	backoff := 50 * time.Millisecond
	var buf []byte
	for len(pts) > 0 {
		buf = buf[:0]
		for _, p := range pts {
			buf = AppendNDJSON(buf, p)
		}
		res, status, err := s.post(ctx, buf)
		if err != nil {
			s.Failures.Add(1)
			if !s.Retry || ctx.Err() != nil {
				return err
			}
			if !sleep(ctx, backoff) {
				return ctx.Err()
			}
			backoff = min(backoff*2, 5*time.Second)
			continue
		}
		s.Accepted.Add(uint64(res.Accepted))
		s.Rejected.Add(uint64(res.Rejected))
		switch status {
		case http.StatusAccepted:
			return nil
		case http.StatusServiceUnavailable:
			s.Dropped.Add(uint64(res.Dropped))
			if !s.Retry {
				return nil
			}
			// The server stops at the first refusal: the dropped points
			// are the tail of this batch.
			pts = pts[len(pts)-res.Dropped:]
			if !sleep(ctx, backoff+time.Duration(rand.Int64N(int64(backoff)))) {
				return ctx.Err()
			}
			backoff = min(backoff*2, 2*time.Second)
		default:
			return fmt.Errorf("ingest: HTTP %d: %v", status, res.Errors)
		}
	}
	return nil
}

func (s *Sender) post(ctx context.Context, body []byte) (ingestResult, int, error) {
	var res ingestResult
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.URL, "/")+"/api/ingest", bytes.NewReader(body))
	if err != nil {
		return res, 0, err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	s.Requests.Add(1)
	resp, err := s.Client.Do(req)
	if err != nil {
		return res, 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusServiceUnavailable {
		if err := json.Unmarshal(b, &res); err != nil {
			return res, resp.StatusCode, fmt.Errorf("ingest response: %w", err)
		}
		return res, resp.StatusCode, nil
	}
	return res, resp.StatusCode, fmt.Errorf("ingest: HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(b))
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
