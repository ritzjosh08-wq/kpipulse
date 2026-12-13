// Package ingest moves points from sources (HTTP, NDJSON streams, CSV
// replay) through a sharded channel pipeline:
//
//	Submit -> [in] -> validate -> route by hash(metric) -> [shard i] -> Processor -> [out] -> sink
//
// Every channel is bounded. Submit never blocks: when the edge queue is
// full the point is dropped and counted, and HTTP clients get 503. Inside
// the pipeline sends block, so pressure propagates back to the edge
// instead of growing memory.
//
// Time is event time. The validator tracks the highest timestamp seen; the
// watermark is that minus the configured lateness. Points older than the
// watermark arrive after their bucket was closed: they are counted as late
// and dropped. The validator sends watermarks to every shard in-band (as
// marker items, in order with the points), so a shard never closes a bucket
// while on-time points for it are still queued, and idle metrics still close
// their buckets.
package ingest

import (
	"context"
	"errors"
	"hash"
	"hash/fnv"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Errors returned by Submit.
var (
	ErrBackpressure = errors.New("ingest queue full")
	ErrClosed       = errors.New("pipeline closed")
)

// Item is a validated point as it travels between stages: no map, so it is
// cheap to copy through channels. Seg is the canonical segment key.
type Item struct {
	Metric string
	TS     int64 // event time, unix nanoseconds
	Value  float64
	Seg    string
	Recv   int64 // wall-clock receive time, unix nanoseconds (latency metrics)
	WM     int64 // watermark when the point was routed
}

// isMark reports whether it is an in-band watermark marker.
func (it *Item) isMark() bool { return it.Metric == "" }

// Processor owns the state of the metrics routed to one shard. All methods
// are called from that shard's goroutine only, so implementations need no
// locks. emit forwards a result to the sink stage.
type Processor[R any] interface {
	// Process handles one on-time point. wm is the current watermark.
	Process(it Item, wm int64, emit func(R))
	// Advance is called when the watermark moves, so idle metrics close
	// their buckets. Watermarks never go backwards.
	Advance(wm int64, emit func(R))
	// Flush closes everything still open; called once during shutdown.
	Flush(emit func(R))
}

// Options configure a pipeline. Zero values get defaults.
type Options struct {
	Shards     int           // detector workers (default 1)
	QueueSize  int           // edge queue capacity (default 65536)
	ShardQueue int           // per-shard queue (default 4096)
	OutQueue   int           // results queue (default 4096)
	Lateness   time.Duration // out-of-order tolerance
	Tick       time.Duration // idle watermark broadcast interval (default 100ms)
	Logger     *slog.Logger
	Now        func() time.Time
}

// Stats are pipeline counters, safe to read at any time.
type Stats struct {
	Accepted atomic.Uint64 // entered the edge queue
	Dropped  atomic.Uint64 // rejected because the edge queue was full
	Invalid  atomic.Uint64 // failed validation
	Late     atomic.Uint64 // older than the watermark
	Emitted  atomic.Uint64 // results delivered to the sink
}

// Pipeline is a running ingestion pipeline. Create it with New, start it
// with Run.
type Pipeline[R any] struct {
	opts   Options
	stats  Stats
	in     chan model.Point
	shards []chan Item
	cmds   []chan func(Processor[R])
	out    chan R
	procs  []Processor[R]
	sink   func(R)

	maxTS atomic.Int64 // highest event time seen
	ready atomic.Bool

	mu     sync.RWMutex // guards closed against sends on a closed channel
	closed bool
	once   sync.Once
	done   chan struct{}
}

// New builds a pipeline. newProc is called once per shard.
func New[R any](opts Options, newProc func(shard int) Processor[R], sink func(R)) *Pipeline[R] {
	if opts.Shards < 1 {
		opts.Shards = 1
	}
	if opts.QueueSize < 1 {
		opts.QueueSize = 65536
	}
	if opts.ShardQueue < 1 {
		opts.ShardQueue = 4096
	}
	if opts.OutQueue < 1 {
		opts.OutQueue = 4096
	}
	if opts.Tick <= 0 {
		opts.Tick = 100 * time.Millisecond
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	p := &Pipeline[R]{
		opts: opts, in: make(chan model.Point, opts.QueueSize),
		out: make(chan R, opts.OutQueue), sink: sink, done: make(chan struct{}),
	}
	p.maxTS.Store(minInt64)
	for i := 0; i < opts.Shards; i++ {
		p.shards = append(p.shards, make(chan Item, opts.ShardQueue))
		p.cmds = append(p.cmds, make(chan func(Processor[R])))
		p.procs = append(p.procs, newProc(i))
	}
	return p
}

const minInt64 = -1 << 63

// Stats returns the live counters.
func (p *Pipeline[R]) Stats() *Stats { return &p.stats }

// Ready reports whether Run has started and not finished.
func (p *Pipeline[R]) Ready() bool { return p.ready.Load() }

// QueueLen returns the number of points waiting at the edge.
func (p *Pipeline[R]) QueueLen() int { return len(p.in) }

// Watermark returns the current watermark; the zero time before any point.
func (p *Pipeline[R]) Watermark() time.Time {
	wm := p.watermark()
	if wm == minInt64 {
		return time.Time{}
	}
	return time.Unix(0, wm).UTC()
}

func (p *Pipeline[R]) watermark() int64 {
	m := p.maxTS.Load()
	if m == minInt64 {
		return minInt64
	}
	return m - int64(p.opts.Lateness)
}

// Submit offers a point without blocking. It returns ErrBackpressure when
// the edge queue is full and ErrClosed after shutdown began. Validation
// happens in the next stage; invalid points are counted, not returned.
func (p *Pipeline[R]) Submit(pt model.Point) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return ErrClosed
	}
	select {
	case p.in <- pt:
		p.stats.Accepted.Add(1)
		return nil
	default:
		p.stats.Dropped.Add(1)
		return ErrBackpressure
	}
}

// SubmitWait is Submit for sources that would rather wait than drop, such
// as file replay. It retries until the point is queued or ctx ends.
func (p *Pipeline[R]) SubmitWait(ctx context.Context, pt model.Point) error {
	for {
		p.mu.RLock()
		if p.closed {
			p.mu.RUnlock()
			return ErrClosed
		}
		select {
		case p.in <- pt:
			p.mu.RUnlock()
			p.stats.Accepted.Add(1)
			return nil
		default:
		}
		p.mu.RUnlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// Close stops accepting points and starts draining. Run returns once every
// queued point has been processed and every result delivered.
func (p *Pipeline[R]) Close() {
	p.once.Do(func() {
		p.mu.Lock()
		p.closed = true
		close(p.in)
		p.mu.Unlock()
	})
}

// Done is closed when Run has fully drained.
func (p *Pipeline[R]) Done() <-chan struct{} { return p.done }

// Each runs fn on every shard's goroutine, one shard at a time, and waits.
// It is how snapshots and queries read processor state without locks.
func (p *Pipeline[R]) Each(ctx context.Context, fn func(shard int, proc Processor[R])) error {
	for i, c := range p.cmds {
		i := i
		finished := make(chan struct{})
		cmd := func(proc Processor[R]) { fn(i, proc); close(finished) }
		select {
		case c <- cmd:
		case <-p.done:
			return ErrClosed
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-finished:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Processors exposes the processors for setup before Run (for example to
// restore a snapshot). Do not touch them while Run is active; use Each.
func (p *Pipeline[R]) Processors() []Processor[R] { return p.procs }

// Run starts all stages and blocks until ctx is cancelled (or Close is
// called) and the pipeline has drained.
func (p *Pipeline[R]) Run(ctx context.Context) {
	var shardWG, sinkWG sync.WaitGroup
	p.ready.Store(true)
	defer p.ready.Store(false)
	defer close(p.done)

	sinkWG.Add(1)
	go func() { // sink stage
		defer sinkWG.Done()
		for r := range p.out {
			p.sink(r)
			p.stats.Emitted.Add(1)
		}
	}()
	for i := range p.shards {
		shardWG.Add(1)
		go func(i int) {
			defer shardWG.Done()
			p.runShard(i)
		}(i)
	}
	validated := make(chan struct{})
	go func() { // validate + route stage
		defer close(validated)
		p.runValidator()
	}()

	stop := context.AfterFunc(ctx, p.Close)
	defer stop()
	<-validated
	for _, c := range p.shards {
		close(c)
	}
	shardWG.Wait()
	close(p.out)
	sinkWG.Wait()
	p.opts.Logger.Debug("pipeline drained", "accepted", p.stats.Accepted.Load(), "emitted", p.stats.Emitted.Load())
}

// runValidator validates, assigns the watermark and routes. It is the only
// writer of maxTS. Every Tick, or after markEvery points, it broadcasts the
// watermark to all shards if it moved.
func (p *Pipeline[R]) runValidator() {
	const markEvery = 1024
	h := fnv.New32a()
	n := uint32(len(p.shards))
	maxTS := p.maxTS.Load()
	var segs segInterner
	sentWM := int64(minInt64)
	since := 0
	tick := time.NewTicker(p.opts.Tick)
	defer tick.Stop()
	broadcast := func() {
		since = 0
		wm := p.watermark()
		if wm == minInt64 || wm == sentWM {
			return
		}
		sentWM = wm
		for _, c := range p.shards {
			c <- Item{WM: wm}
		}
	}
	for {
		var pt model.Point
		var ok bool
		select {
		case pt, ok = <-p.in:
			if !ok {
				return
			}
		case <-tick.C:
			broadcast()
			continue
		}
		if err := pt.Validate(); err != nil {
			p.stats.Invalid.Add(1)
			continue
		}
		ts := pt.TS.UnixNano()
		wm := p.watermark()
		if ts < wm {
			p.stats.Late.Add(1)
			continue
		}
		if ts > maxTS {
			maxTS = ts
			p.maxTS.Store(ts)
		}
		it := Item{Metric: pt.Metric, TS: ts, Value: pt.Value, Seg: segs.key(pt.Dims), Recv: p.opts.Now().UnixNano(), WM: wm}
		p.shards[shardFor(h, pt.Metric, n)] <- it
		if since++; since >= markEvery {
			broadcast()
		}
	}
}

func (p *Pipeline[R]) runShard(i int) {
	proc, in, cmds := p.procs[i], p.shards[i], p.cmds[i]
	emit := func(r R) { p.out <- r }
	for {
		select {
		case it, ok := <-in:
			if !ok {
				proc.Flush(emit)
				return
			}
			if it.isMark() {
				proc.Advance(it.WM, emit)
				continue
			}
			proc.Process(it, it.WM, emit)
		case fn := <-cmds:
			fn(proc)
		}
	}
}

// segInterner builds segment keys into a reused buffer and interns them,
// so the steady-state ingest path does not allocate a key per point. It
// is owned by the validator goroutine.
type segInterner struct {
	buf []byte
	m   map[string]string
}

// maxInterned bounds the table; it is reset when full (cardinality is
// capped per metric downstream anyway).
const maxInterned = 1 << 16

func (s *segInterner) key(dims map[string]string) string {
	if len(dims) == 0 {
		return ""
	}
	s.buf = model.AppendSegmentKey(s.buf[:0], dims)
	if k, ok := s.m[string(s.buf)]; ok { // no allocation for the lookup
		return k
	}
	if s.m == nil || len(s.m) >= maxInterned {
		s.m = make(map[string]string, 256)
	}
	k := string(s.buf)
	s.m[k] = k
	return k
}

// ShardFor returns the shard (0..n-1) that owns metric: FNV-1a of the
// name modulo n. Recovery uses it to hand detector state to the same shard
// that will receive the metric's points.
func ShardFor(metric string, n int) int {
	return shardFor(fnv.New32a(), metric, uint32(max(n, 1)))
}

func shardFor(h hash.Hash32, metric string, n uint32) int {
	if n <= 1 {
		return 0
	}
	h.Reset()
	h.Write([]byte(metric))
	return int(h.Sum32() % n)
}

type discard struct{}

func (discard) Write(b []byte) (int, error) { return len(b), nil }
