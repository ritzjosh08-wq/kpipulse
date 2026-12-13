package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// LoadOptions configure a load test.
type LoadOptions struct {
	URL      string
	Token    string
	Rate     int           // points per second
	Duration time.Duration // of sending
	Metrics  int           // distinct metrics (load_00…)
	Segments int           // distinct dimension values per metric
	Workers  int           // concurrent HTTP senders
	Batch    int           // points per request
	Lateness time.Duration // the server's configured lateness
	Warmup   time.Duration // latencies of buckets closing earlier are ignored
	Client   *http.Client
}

// LoadReport is the outcome of a load test.
type LoadReport struct {
	Sent, Accepted, Dropped, Rejected uint64
	Requests, Failures                uint64
	Elapsed                           time.Duration
	Bucket                            time.Duration
	Buckets                           int // closed buckets observed on the stream
	P50, P90, P99, Max                time.Duration
	ServerP50, ServerP99              float64 // seconds, from /metrics
	ServerIngested                    float64
}

// Throughput is accepted points per second of sending.
func (r LoadReport) Throughput() float64 { return float64(r.Accepted) / r.Elapsed.Seconds() }

// RunLoad pushes Rate points per second at the server for Duration and
// measures detection latency end to end: for every closed bucket of a
// load metric that arrives on /api/stream, the time from the moment the
// bucket could close (its end plus the server's lateness, when the point
// that advances the watermark past it is generated) to its arrival at
// the client. This covers batching, HTTP, queues, bucketing, all
// detectors, root cause, the store and the SSE fan-out.
func RunLoad(ctx context.Context, o LoadOptions, progress io.Writer) (LoadReport, error) {
	var rep LoadReport
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: o.Workers * 2}}
	}
	info, err := getJSON[struct {
		Bucket string `json:"bucket"`
	}](ctx, o.Client, o.URL+"/api/kpis", o.Token)
	if err != nil {
		return rep, fmt.Errorf("reach kpipulse: %w", err)
	}
	if rep.Bucket, err = time.ParseDuration(info.Bucket); err != nil {
		return rep, fmt.Errorf("server bucket %q: %w", info.Bucket, err)
	}

	// Latency collection from the event stream.
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	var mu sync.Mutex
	var lats []time.Duration
	start := time.Now()
	ready := make(chan error, 1)
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		readStream(streamCtx, o, ready, func(metric string, ts time.Time, recv time.Time) {
			if !strings.HasPrefix(metric, "load_") {
				return
			}
			closeAt := ts.Add(rep.Bucket + o.Lateness)
			if closeAt.Before(start.Add(o.Warmup)) {
				return
			}
			mu.Lock()
			lats = append(lats, recv.Sub(closeAt))
			mu.Unlock()
		})
	}()
	if err := <-ready; err != nil {
		return rep, fmt.Errorf("event stream: %w", err)
	}

	// Senders.
	s := &Sender{URL: o.URL, Token: o.Token, Client: o.Client}
	batches := make(chan []model.Point, o.Workers*2)
	var wg sync.WaitGroup
	for i := 0; i < o.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range batches {
				_ = s.Send(ctx, b) // failures are counted
			}
		}()
	}

	// Producer: event time is wall time, so a bucket can close as soon as
	// the clock passes its end plus the lateness.
	names := make([]string, o.Metrics)
	for i := range names {
		names[i] = fmt.Sprintf("load_%02d", i)
	}
	dims := make([]map[string]string, o.Segments)
	for i := range dims {
		dims[i] = map[string]string{"segment": fmt.Sprintf("s%02d", i)}
	}
	tick := time.NewTicker(2 * time.Millisecond)
	end := start.Add(o.Duration)
	var sent uint64
	batch := make([]model.Point, 0, o.Batch)
	lastReport := start
	for now := range tick.C {
		if ctx.Err() != nil || now.After(end) {
			break
		}
		due := uint64(now.Sub(start).Seconds() * float64(o.Rate))
		for ; sent < due; sent++ {
			i := int(sent)
			batch = append(batch, model.Point{Metric: names[i%o.Metrics], TS: now, Value: 100 + float64(i%17), Dims: dims[(i/o.Metrics)%o.Segments]})
			if len(batch) == o.Batch {
				batches <- batch
				batch = make([]model.Point, 0, o.Batch)
			}
		}
		// Flush partial batches often so low rates don't add latency.
		if len(batch) > 0 && len(batches) == 0 {
			batches <- batch
			batch = make([]model.Point, 0, o.Batch)
		}
		if progress != nil && now.Sub(lastReport) >= 5*time.Second {
			lastReport = now
			fmt.Fprintf(progress, "  %4.0fs  sent %d  accepted %d  dropped %d\n", now.Sub(start).Seconds(), sent, s.Accepted.Load(), s.Dropped.Load())
		}
	}
	tick.Stop()
	if len(batch) > 0 {
		batches <- batch
	}
	close(batches)
	wg.Wait()
	rep.Elapsed = time.Since(start)
	// Keep the clock moving past the last buckets so they close: a few
	// points per metric after the end, then wait for the stream.
	tail := make([]model.Point, 0, o.Metrics)
	for _, n := range names {
		tail = append(tail, model.Point{Metric: n, TS: time.Now().Add(rep.Bucket + o.Lateness), Value: 100, Dims: dims[0]})
	}
	_ = s.Send(ctx, tail)
	sent += uint64(len(tail))
	rep.Sent = sent
	sleep(ctx, 500*time.Millisecond)
	stopStream()
	<-streamDone

	rep.Accepted, rep.Dropped, rep.Rejected = s.Accepted.Load(), s.Dropped.Load(), s.Rejected.Load()
	rep.Requests, rep.Failures = s.Requests.Load(), s.Failures.Load()
	sort.Slice(lats, func(i, j int) bool { return lats[i] < lats[j] })
	rep.Buckets = len(lats)
	if n := len(lats); n > 0 {
		q := func(p float64) time.Duration { return lats[min(n-1, int(math.Ceil(p*float64(n)))-1)] }
		rep.P50, rep.P90, rep.P99, rep.Max = q(0.50), q(0.90), q(0.99), lats[n-1]
	}
	if m, err := scrape(ctx, o.Client, o.URL+"/metrics", o.Token); err == nil {
		rep.ServerP50 = histQuantile(m, "kpipulse_pipeline_latency_seconds", 0.5)
		rep.ServerP99 = histQuantile(m, "kpipulse_pipeline_latency_seconds", 0.99)
		rep.ServerIngested = m["kpipulse_points_ingested_total"]
	}
	return rep, nil
}

// readStream reads /api/stream and calls fn for every "point" event.
func readStream(ctx context.Context, o LoadOptions, ready chan<- error, fn func(metric string, ts, recv time.Time)) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, o.URL+"/api/stream", nil)
	if o.Token != "" {
		req.Header.Set("Authorization", "Bearer "+o.Token)
	}
	client := &http.Client{Transport: o.Client.Transport} // no timeout: the stream is long-lived
	resp, err := client.Do(req)
	if err != nil {
		ready <- err
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		ready <- fmt.Errorf("HTTP %d", resp.StatusCode)
		return
	}
	ready <- nil
	r := bufio.NewReaderSize(resp.Body, 64<<10)
	var event string
	var ev struct {
		Metric string `json:"metric"`
		Point  struct {
			TS time.Time `json:"ts"`
		} `json:"point"`
	}
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return
		}
		recv := time.Now()
		switch {
		case len(line) > 7 && string(line[:7]) == "event: ":
			event = strings.TrimSpace(string(line[7:]))
		case len(line) > 6 && string(line[:6]) == "data: " && event == "point":
			if json.Unmarshal(line[6:], &ev) == nil {
				fn(ev.Metric, ev.Point.TS, recv)
			}
		case len(line) <= 1:
			event = ""
		}
	}
}

func getJSON[T any](ctx context.Context, c *http.Client, url, token string) (T, error) {
	var v T
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return v, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return v, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return v, json.NewDecoder(resp.Body).Decode(&v)
}

// scrape reads a Prometheus text page into "name{labels}" → value.
func scrape(ctx context.Context, c *http.Client, url, token string) (map[string]float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return parseExposition(resp.Body)
}

func parseExposition(r io.Reader) (map[string]float64, error) {
	out := map[string]float64{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			continue
		}
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			continue
		}
		out[line[:i]] = v
	}
	return out, sc.Err()
}

// histQuantile estimates a quantile from a scraped histogram the way
// Prometheus' histogram_quantile does.
func histQuantile(m map[string]float64, name string, q float64) float64 {
	type bkt struct{ le, n float64 }
	var bs []bkt
	for k, v := range m {
		if !strings.HasPrefix(k, name+`_bucket{le="`) {
			continue
		}
		s := strings.TrimSuffix(strings.TrimPrefix(k, name+`_bucket{le="`), `"}`)
		le, err := strconv.ParseFloat(s, 64)
		if s == "+Inf" {
			le, err = math.Inf(1), nil
		}
		if err == nil {
			bs = append(bs, bkt{le, v})
		}
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].le < bs[j].le })
	if len(bs) == 0 || bs[len(bs)-1].n == 0 {
		return math.NaN()
	}
	rank := q * bs[len(bs)-1].n
	prevLe, prevN := 0.0, 0.0
	for _, b := range bs {
		if b.n >= rank {
			if math.IsInf(b.le, 1) {
				return prevLe
			}
			if b.n == prevN {
				return b.le
			}
			return prevLe + (b.le-prevLe)*(rank-prevN)/(b.n-prevN)
		}
		prevLe, prevN = b.le, b.n
	}
	return prevLe
}
