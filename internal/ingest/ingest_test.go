package ingest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

var t0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func TestDecode(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		want     int
		rejected int
		errLine  int // >0: expect a *LineError at this line
	}{
		{"ndjson", `{"metric":"a","ts":"2026-03-01T12:00:00Z","value":1}` + "\n\n" + `{"metric":"b","ts":1772366400,"value":2,"dims":{"region":"eu"}}`, 2, 0, 0},
		{"array", `[{"metric":"a","ts":1772366400000,"value":1},{"metric":"b","ts":1772366400,"value":2}]`, 2, 0, 0},
		{"empty", "  \n", 0, 0, 0},
		{"syntax line 2", `{"metric":"a","ts":1772366400,"value":1}` + "\n{oops}\n", 1, 0, 2},
		{"bad array", `[{"metric":"a"`, 0, 0, 1},
		{"missing value", `{"metric":"a","ts":1772366400}`, 0, 1, 0},
		{"missing metric", `{"ts":1772366400,"value":1}`, 0, 1, 0},
		{"bad ts", `{"metric":"a","ts":"yesterday","value":1}`, 0, 0, 1},
		{"array invalid element", `[{"metric":"a","ts":1772366400,"value":1},{"ts":1,"value":1}]`, 1, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []model.Point
			rejected := 0
			err := Decode(strings.NewReader(tt.body), func(p model.Point) error { got = append(got, p); return nil },
				func(*LineError) { rejected++ })
			var le *LineError
			if tt.errLine > 0 {
				if !errors.As(err, &le) || le.Line != tt.errLine {
					t.Fatalf("err = %v, want line %d", err, tt.errLine)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tt.want || rejected != tt.rejected {
				t.Fatalf("got %d points, %d rejected; want %d, %d", len(got), rejected, tt.want, tt.rejected)
			}
		})
	}
}

func TestUnixTimes(t *testing.T) {
	tests := []struct {
		in   float64
		want time.Time
	}{
		{1772366400, t0},
		{1772366400000, t0},
		{1772366400.5, t0.Add(500 * time.Millisecond)},
	}
	for _, tt := range tests {
		if got := unixToTime(tt.in); !got.Equal(tt.want) {
			t.Errorf("unixToTime(%v) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// collector is a Processor that records points and closes one "bucket"
// per distinct minute when the watermark passes it.
type collector struct {
	mu     *sync.Mutex
	seen   map[string]int
	open   map[int64]int // minute -> count
	shard  int
	shards map[string]int // metric -> shard, to check routing
}

type out struct {
	minute int64
	count  int
}

func (c *collector) Process(it Item, wm int64, emit func(out)) {
	c.mu.Lock()
	c.seen[it.Metric+"|"+it.Seg]++
	if s, ok := c.shards[it.Metric]; ok && s != c.shard {
		panic("metric routed to two shards")
	}
	c.shards[it.Metric] = c.shard
	c.mu.Unlock()
	c.open[it.TS/int64(time.Minute)]++
	c.Advance(wm, emit)
}

func (c *collector) Advance(wm int64, emit func(out)) {
	for m, n := range c.open {
		if (m+1)*int64(time.Minute) <= wm {
			emit(out{m, n})
			delete(c.open, m)
		}
	}
}

func (c *collector) Flush(emit func(out)) {
	for m, n := range c.open {
		emit(out{m, n})
		delete(c.open, m)
	}
}

func newTestPipeline(opts Options) (*Pipeline[out], *[]out, *sync.Mutex, map[string]int) {
	var mu sync.Mutex
	seen := map[string]int{}
	shards := map[string]int{}
	var results []out
	p := New(opts, func(i int) Processor[out] {
		return &collector{mu: &mu, seen: seen, open: map[int64]int{}, shard: i, shards: shards}
	}, func(o out) { mu.Lock(); results = append(results, o); mu.Unlock() })
	return p, &results, &mu, seen
}

func TestPipelineRoutesAndDrains(t *testing.T) {
	p, results, mu, seen := newTestPipeline(Options{Shards: 4, Lateness: time.Minute})
	go p.Run(context.Background())
	total := 0
	for i := 0; i < 200; i++ {
		for _, m := range []string{"revenue", "orders", "sessions", "errors", "latency"} {
			pt := model.Point{Metric: m, TS: t0.Add(time.Duration(i) * 10 * time.Second), Value: 1, Dims: map[string]string{"region": "eu"}}
			if err := p.SubmitWait(context.Background(), pt); err != nil {
				t.Fatal(err)
			}
			total++
		}
	}
	p.Close()
	<-p.Done()
	mu.Lock()
	defer mu.Unlock()
	sum := 0
	for _, r := range *results {
		sum += r.count
	}
	if sum != total {
		t.Fatalf("emitted %d points in buckets, want %d", sum, total)
	}
	if seen["revenue|region=eu"] != 200 {
		t.Fatalf("seen = %v", seen)
	}
	if st := p.Stats(); st.Accepted.Load() != uint64(total) || st.Late.Load() != 0 {
		t.Fatalf("stats accepted=%d late=%d", st.Accepted.Load(), st.Late.Load())
	}
	if err := p.Submit(model.Point{Metric: "x", TS: t0}); !errors.Is(err, ErrClosed) {
		t.Fatalf("submit after close: %v", err)
	}
}

func TestPipelineLatenessAndInvalid(t *testing.T) {
	tests := []struct {
		name     string
		lateness time.Duration
		offsets  []time.Duration // event-time offsets, in submit order
		late     uint64
	}{
		{"in order", time.Minute, []time.Duration{0, time.Second, 2 * time.Second}, 0},
		{"within lateness", time.Minute, []time.Duration{0, 50 * time.Second, 10 * time.Second}, 0},
		{"beyond lateness", time.Minute, []time.Duration{0, 5 * time.Minute, time.Minute}, 1},
		{"zero lateness", 0, []time.Duration{time.Minute, 0}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _, _, _ := newTestPipeline(Options{Lateness: tt.lateness})
			go p.Run(context.Background())
			for _, off := range tt.offsets {
				_ = p.SubmitWait(context.Background(), model.Point{Metric: "m", TS: t0.Add(off), Value: 1})
			}
			_ = p.SubmitWait(context.Background(), model.Point{Metric: "", TS: t0}) // invalid
			p.Close()
			<-p.Done()
			if got := p.Stats().Late.Load(); got != tt.late {
				t.Errorf("late = %d, want %d", got, tt.late)
			}
			if got := p.Stats().Invalid.Load(); got != 1 {
				t.Errorf("invalid = %d, want 1", got)
			}
		})
	}
}

func TestPipelineIdleMetricsCloseOnWatermark(t *testing.T) {
	p, results, mu, _ := newTestPipeline(Options{Shards: 2, Lateness: 0, Tick: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	_ = p.Submit(model.Point{Metric: "quiet", TS: t0, Value: 1})
	_ = p.Submit(model.Point{Metric: "busy", TS: t0.Add(3 * time.Minute), Value: 1})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(*results)
		mu.Unlock()
		if n >= 1 {
			if !p.Watermark().Equal(t0.Add(3 * time.Minute)) {
				t.Fatalf("watermark = %v", p.Watermark())
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("quiet metric's bucket never closed")
}

func TestPipelineBackpressureAndEach(t *testing.T) {
	block := make(chan struct{})
	p := New(Options{QueueSize: 2, ShardQueue: 1, OutQueue: 1}, func(int) Processor[out] {
		return &collector{mu: &sync.Mutex{}, seen: map[string]int{}, open: map[int64]int{}, shards: map[string]int{}}
	}, func(out) { <-block })
	ctx, cancel := context.WithCancel(context.Background())
	go p.Run(ctx)
	if err := p.Each(ctx, func(shard int, proc Processor[out]) {}); err != nil {
		t.Fatal(err)
	}
	dropped := 0
	for i := 0; i < 100; i++ {
		// each point opens and closes a bucket: results pile up behind the blocked sink
		if err := p.Submit(model.Point{Metric: "m", TS: t0.Add(time.Duration(i) * time.Minute), Value: 1}); errors.Is(err, ErrBackpressure) {
			dropped++
		}
	}
	if dropped == 0 || p.Stats().Dropped.Load() != uint64(dropped) {
		t.Fatalf("dropped=%d stats=%d", dropped, p.Stats().Dropped.Load())
	}
	close(block)
	cancel()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline did not drain after cancel")
	}
	if p.Ready() {
		t.Fatal("still ready after drain")
	}
	if err := p.Each(context.Background(), func(int, Processor[out]) {}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Each after close: %v", err)
	}
}

type fakeSub struct {
	mu    sync.Mutex
	pts   []model.Point
	full  bool
	limit int // refuse once this many are queued (0: no limit)
}

func (f *fakeSub) Submit(p model.Point) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.full || f.limit > 0 && len(f.pts) >= f.limit {
		return ErrBackpressure
	}
	f.pts = append(f.pts, p)
	return nil
}

func (f *fakeSub) SubmitWait(_ context.Context, p model.Point) error { return f.Submit(p) }

func (f *fakeSub) len() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.pts) }

func TestHandler(t *testing.T) {
	good := `{"metric":"a","ts":1772366400,"value":1}`
	tests := []struct {
		name   string
		body   string
		full   bool
		limit  int
		status int
		sub    string
	}{
		{"ok", good + "\n" + good, false, 0, 202, `"accepted":2`},
		{"invalid point", good + "\n" + `{"ts":1,"value":1}`, false, 0, 202, `"rejected":1`},
		{"syntax", good + "\n{", false, 0, 400, "line 2"},
		{"full", good, true, 0, 503, `"dropped":1`},
		{"tail dropped", good + "\n" + good + "\n" + good, false, 1, 503, `"accepted":1,"rejected":0,"dropped":2`},
		{"too big", `[` + strings.Repeat(" ", MaxBody) + `]`, false, 0, 413, "larger"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := &fakeSub{full: tt.full, limit: tt.limit}
			rec := httptest.NewRecorder()
			Handler(sub).ServeHTTP(rec, httptest.NewRequest("POST", "/api/ingest", strings.NewReader(tt.body)))
			if rec.Code != tt.status || !strings.Contains(rec.Body.String(), tt.sub) {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
			if tt.status == 400 && sub.len() != 0 {
				t.Fatal("points queued despite syntax error")
			}
			if tt.status == 503 && rec.Header().Get("Retry-After") == "" {
				t.Fatal("no Retry-After")
			}
		})
	}
}

func TestReadStreamTCPAndReconnect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for i := 0; i < 2; i++ { // two connections: proves reconnect
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fmt.Fprintf(c, "{\"metric\":\"tcp\",\"ts\":%d,\"value\":%d}\nnot json\n", 1772366400+i, i)
			c.Close()
		}
	}()
	sub := &fakeSub{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		done <- ReadStream(ctx, "tcp://"+ln.Addr().String(), sub, StreamOptions{MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond})
	}()
	waitFor(t, func() bool { return sub.len() >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestReadStreamHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"metric":"http","ts":1772366400,"value":1}`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	sub := &fakeSub{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- ReadStream(ctx, srv.URL, sub, StreamOptions{}) }()
	waitFor(t, func() bool { return sub.len() == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := ReadStream(ctx, "udp://x", sub, StreamOptions{}); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}
}

func TestParseSpeed(t *testing.T) {
	tests := []struct {
		in   string
		want float64
		err  bool
	}{
		{"10x", 10, false}, {"2.5", 2.5, false}, {"max", 0, false}, {"", 0, false}, {"-1x", 0, true}, {"fast", 0, true},
	}
	for _, tt := range tests {
		got, err := ParseSpeed(tt.in)
		if (err != nil) != tt.err || got != tt.want {
			t.Errorf("ParseSpeed(%q) = %v, %v", tt.in, got, err)
		}
	}
}

func TestReplayCSV(t *testing.T) {
	tests := []struct {
		name     string
		csv      string
		speed    float64
		rows     int
		rejected int
		err      string
	}{
		{"ok", "ts,metric,value,region,channel\n2026-03-01T12:00:00Z,revenue,10,eu,mobile\n1772366460,revenue,12,us,\n", 0, 2, 0, ""},
		{"paced", "ts,metric,value\n1772366400,a,1\n1772366400.05,a,2\n", 1, 2, 0, ""},
		{"bad row", "ts,metric,value\nnope,a,1\n1772366400,a,x\n1772366400,a,1\n", 0, 3, 2, ""},
		{"bad header", "time,metric,value\n", 0, 0, 0, "must start with"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := &fakeSub{}
			st, err := ReplayCSV(context.Background(), strings.NewReader(tt.csv), tt.speed, sub)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil || st.Rows != tt.rows || st.Rejected != tt.rejected {
				t.Fatalf("stats %+v, err %v", st, err)
			}
			if tt.name == "ok" {
				if p := sub.pts[0]; p.Dims["region"] != "eu" || p.Dims["channel"] != "mobile" {
					t.Fatalf("dims %v", p.Dims)
				}
				if _, ok := sub.pts[1].Dims["channel"]; ok {
					t.Fatal("empty cell became a dimension")
				}
			}
		})
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
