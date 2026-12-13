package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

func ndjsonLines(n int) []byte {
	var b bytes.Buffer
	t0 := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `{"metric":"revenue","ts":"%s","value":%d.25,"dims":{"region":"eu","channel":"mobile"}}`+"\n",
			t0.Add(time.Duration(i)*time.Second).Format(time.RFC3339), 100+i%50)
	}
	return b.Bytes()
}

func BenchmarkParsePoint(b *testing.B) {
	line := []byte(`{"metric":"revenue","ts":"2026-03-02T10:00:00Z","value":123.25,"dims":{"region":"eu","channel":"mobile"}}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(line)))
	for i := 0; i < b.N; i++ {
		if _, err := ParsePoint(line); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeNDJSON(b *testing.B) {
	data := ndjsonLines(1000)
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	for i := 0; i < b.N; i++ {
		n := 0
		if err := DecodeNDJSON(bytes.NewReader(data), func(model.Point) error { n++; return nil }, nil); err != nil || n != 1000 {
			b.Fatal(err, n)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*1000), "ns/point")
}

// BenchmarkPipelineSubmit measures the ingest path end to end: validation
// and routing, the shard queues, bucketing in a processor and delivery to
// the sink.
func BenchmarkPipelineSubmit(b *testing.B) {
	p, _, _, _ := newTestPipeline(Options{Shards: 4, QueueSize: 1 << 16})
	ctx, cancel := context.WithCancel(context.Background())
	go p.Run(ctx)
	metrics := []string{"revenue", "orders", "sessions", "checkout_errors", "latency_ms"}
	pts := make([]model.Point, 4096)
	t0 := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	for i := range pts {
		pts[i] = model.Point{Metric: metrics[i%len(metrics)], TS: t0.Add(time.Duration(i) * time.Millisecond), Value: float64(i % 100), Dims: map[string]string{"region": "eu"}}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pt := pts[i%len(pts)]
		pt.TS = t0.Add(time.Duration(i) * time.Millisecond)
		if err := p.SubmitWait(ctx, pt); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	cancel()
	<-p.Done()
}

func FuzzDecodeNDJSON(f *testing.F) {
	seeds := []string{
		`{"metric":"revenue","ts":"2026-03-02T10:00:00Z","value":1.5,"dims":{"region":"eu"}}`,
		`{"metric":"orders","ts":1772445600,"value":3}` + "\n\n" + `{"metric":"orders","ts":1772445600123,"value":4}`,
		`[{"metric":"a","ts":1,"value":1}]`,
		`{"metric":"x","ts":"nope","value":1}`,
		`{"metric":"","value":null}`,
		`{"metric":"x","ts":1e300,"value":1e308}`,
		`{"metric":"x","ts":-5,"value":-0}`,
		"{\"metric\":\"\xff\",\"ts\":1,\"value\":1}",
		`{"metric":"x","ts":1,"value":1,"dims":{"":""}}`,
		strings.Repeat(" ", 100) + "\n{",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var pts []model.Point
		var bad []*LineError
		err := Decode(bytes.NewReader(data), func(p model.Point) error { pts = append(pts, p); return nil }, func(e *LineError) { bad = append(bad, e) })
		// Every point handed out is valid, whatever the input.
		for _, p := range pts {
			if verr := p.Validate(); verr != nil {
				t.Fatalf("invalid point %+v passed: %v", p, verr)
			}
		}
		for _, e := range bad {
			if e.Line < 1 || e.Err == nil {
				t.Fatalf("bad line error %+v", e)
			}
		}
		if err != nil {
			var le *LineError
			if !asLineError(err, &le) && err != io.ErrUnexpectedEOF {
				t.Fatalf("unexpected error type %T: %v", err, err)
			}
		}
		// A single NDJSON line parses the same way through both entry points.
		if !bytes.ContainsAny(data, "\n\r") && len(bytes.TrimSpace(data)) > 0 && bytes.TrimSpace(data)[0] == '{' {
			p1, err1 := ParsePoint(bytes.TrimSpace(data))
			if (err1 == nil) != (len(pts) == 1) {
				t.Fatalf("ParsePoint err=%v but Decode gave %d points (err %v)", err1, len(pts), err)
			}
			if err1 == nil && (p1.Metric != pts[0].Metric || !p1.TS.Equal(pts[0].TS) || p1.Value != pts[0].Value) {
				t.Fatalf("ParsePoint %+v != Decode %+v", p1, pts[0])
			}
		}
	})
}

func asLineError(err error, le **LineError) bool { return errors.As(err, le) }

// FuzzFastParse checks that whenever the fast path accepts an input,
// encoding/json accepts it too and produces the same point.
func FuzzFastParse(f *testing.F) {
	for _, s := range []string{
		`{"metric":"revenue","ts":"2026-03-02T10:00:00.5+02:00","value":-1.5e3,"dims":{"region":"eu","channel":"mobile"}}`,
		` { "value" : 0 , "metric":"a" , "ts" : 1772445600123 } `,
		`{"metric":"ü","ts":1,"value":1,"dims":{}}`,
		`{"metric":"a","metric":"b","ts":1,"value":1}`,
		`{"Metric":"a","ts":1,"value":1}`,
		`{"metric":"a","ts":1,"value":01}`,
		`{"metric":"a","ts":1,"value":1.}`,
		`{"metric":"a","ts":1,"value":1e400}`,
		`{"metric":"aé","ts":1,"value":1}`,
		`{"metric":"a","ts":1,"value":1} x`,
		`{}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var fast wirePoint
		if !(&fastParser{intern: map[string]string{}}).parse(data, &fast) {
			return
		}
		var slow wirePoint
		if err := json.Unmarshal(data, &slow); err != nil {
			t.Fatalf("fast path accepted %q, encoding/json: %v", data, err)
		}
		same := fast.Metric == slow.Metric && time.Time(fast.TS).Equal(time.Time(slow.TS)) &&
			(fast.Value == nil) == (slow.Value == nil) && reflect.DeepEqual(fast.Dims, slow.Dims)
		if same && fast.Value != nil {
			same = math.Float64bits(*fast.Value) == math.Float64bits(*slow.Value)
		}
		if !same {
			t.Fatalf("input %q\nfast %+v\nslow %+v", data, fast, slow)
		}
	})
}

func TestFastParseFallsBack(t *testing.T) {
	tests := []struct {
		in   string
		fast bool
	}{
		{`{"metric":"revenue","ts":"2026-03-02T10:00:00Z","value":1,"dims":{"region":"eu"}}`, true},
		{`{"metric":"revenue","ts":1772445600,"value":-0.5e-3}`, true},
		{`{"metric":"a\"b","ts":1,"value":1}`, false},    // escape
		{`{"Metric":"a","ts":1,"value":1}`, false},       // case-insensitive key
		{`{"metric":"a","ts":1,"value":null}`, false},    // null
		{`{"metric":"a","ts":1,"value":1,"x":2}`, false}, // unknown key
		{`{"metric":"a","ts":1,"value":1,"dims":{"k":1}}`, false},
		{`{"metric":"a","ts":1,"value":1}{}`, false},
		{"{\"metric\":\"\xff\",\"ts\":1,\"value\":1}", false}, // invalid UTF-8
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			var w wirePoint
			if got := (&fastParser{}).parse([]byte(tt.in), &w); got != tt.fast {
				t.Fatalf("fast path = %v, want %v", got, tt.fast)
			}
			// Either way ParsePoint gives the encoding/json answer.
			var slow wirePoint
			jerr := json.Unmarshal([]byte(tt.in), &slow)
			_, perr := ParsePoint([]byte(tt.in))
			if jerr != nil && perr == nil {
				t.Fatalf("ParsePoint accepted what encoding/json rejects: %v", jerr)
			}
		})
	}
}
