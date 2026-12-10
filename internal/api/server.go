// Package api exposes the engine over HTTP: JSON endpoints, a
// Server-Sent Events live stream, Prometheus metrics and the dashboard.
//
//	POST /api/ingest      NDJSON or a JSON array of events
//	GET  /api/kpis        KPI definitions with recent points (?points=180)
//	GET  /api/anomalies   recent anomalies, newest first (?limit=50)
//	GET  /api/incidents   incidents, open first
//	GET  /api/stream      live analysed buckets (text/event-stream)
//	GET  /metrics         Prometheus metrics
//	GET  /healthz         liveness probe
//	GET  /                embedded dashboard
package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

// MaxBodyBytes limits the size of one ingest request.
const MaxBodyBytes = 16 << 20

// Options configures a Server.
type Options struct {
	// Static serves the dashboard at "/". Nil disables it.
	Static http.Handler
	// Logger receives request logs at debug level. Nil uses slog.Default().
	Logger *slog.Logger
	// Heartbeat is the SSE keep-alive interval (default 15s).
	Heartbeat time.Duration
	// Now returns the current time; used for events without a timestamp.
	Now func() time.Time
}

// Server is the HTTP front end of an Engine.
type Server struct {
	eng  *engine.Engine
	opts Options
	mux  *http.ServeMux
}

// New creates a server for eng.
func New(eng *engine.Engine, opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = 15 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{eng: eng, opts: opts, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /api/ingest", s.ingest)
	s.mux.HandleFunc("GET /api/kpis", s.kpis)
	s.mux.HandleFunc("GET /api/anomalies", s.anomalies)
	s.mux.HandleFunc("GET /api/incidents", s.incidents)
	s.mux.HandleFunc("GET /api/stream", s.stream)
	s.mux.HandleFunc("GET /metrics", s.metrics)
	s.mux.HandleFunc("GET /healthz", s.healthz)
	if opts.Static != nil {
		// Exact root only, so unknown /api paths get 404/405, not the page.
		s.mux.Handle("GET /{$}", opts.Static)
	}
	return s
}

// ServeHTTP implements http.Handler with request logging.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(rec, r)
	s.opts.Logger.Debug("http", "method", r.Method, "path", r.URL.Path, "status", rec.status,
		"duration", time.Since(start).Round(time.Microsecond))
}

// IngestResponse is the body returned by POST /api/ingest.
type IngestResponse struct {
	Accepted int    `json:"accepted"`
	Rejected int    `json:"rejected"`
	Error    string `json:"error,omitempty"`
}

func (s *Server) ingest(w http.ResponseWriter, r *http.Request) {
	body := http.MaxBytesReader(w, r.Body, MaxBodyBytes)
	events, err := decodeEvents(body)
	if err != nil {
		status := http.StatusBadRequest
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, status, IngestResponse{Error: err.Error()})
		return
	}
	now := s.opts.Now()
	var res IngestResponse
	for _, ev := range events {
		if ev.Time.IsZero() {
			ev.Time = now
		}
		switch err := s.eng.Ingest(ev); {
		case err == nil:
			res.Accepted++
		case errors.Is(err, engine.ErrBackpressure):
			res.Error = "ingest queue full, retry later"
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, res)
			return
		default:
			res.Rejected++
			if res.Error == "" {
				res.Error = err.Error()
			}
		}
	}
	writeJSON(w, http.StatusAccepted, res)
}

// decodeEvents reads either a JSON array of events or NDJSON (one event
// per line). The whole body is parsed before anything is ingested.
func decodeEvents(r io.Reader) ([]stream.Event, error) {
	br := bufio.NewReader(r)
	first, err := peekNonSpace(br)
	if err == io.EOF {
		return nil, errors.New("empty body")
	}
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(br)
	if first == '[' {
		var events []stream.Event
		if err := dec.Decode(&events); err != nil {
			return nil, fmt.Errorf("invalid JSON array: %w", err)
		}
		return events, nil
	}
	var events []stream.Event
	for n := 1; ; n++ {
		var ev stream.Event
		err := dec.Decode(&ev)
		if err == io.EOF {
			return events, nil
		}
		if err != nil {
			return nil, fmt.Errorf("invalid JSON in event %d: %w", n, err)
		}
		events = append(events, ev)
	}
}

func peekNonSpace(br *bufio.Reader) (byte, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		if !bytes.ContainsRune([]byte(" \t\r\n"), rune(b)) {
			return b, br.UnreadByte()
		}
	}
}

func (s *Server) kpis(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.eng.Store.KPIs(intParam(r, "points", 180, 1, 10000), time.Time{}, time.Time{}))
}

func (s *Server) anomalies(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.eng.Store.Anomalies(store.AnomalyQuery{Limit: intParam(r, "limit", 50, 1, 500)}))
}

func (s *Server) incidents(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.eng.Store.Incidents(""))
}

func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = s.eng.Metrics.WritePrometheus(w)
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "ok",
		"last_bucket": s.eng.Metrics.LastBucket.Load(),
		"subscribers": s.eng.Hub.Subscribers(),
	})
}

// stream relays analysed buckets as Server-Sent Events until the client
// disconnects. A heartbeat keeps proxies from closing idle connections.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	msgs, cancel := s.eng.Hub.Subscribe(64)
	defer cancel()
	fmt.Fprint(w, "retry: 3000\n\n")
	flusher.Flush()

	tick := time.NewTicker(s.opts.Heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case m := <-msgs:
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m.Event, m.Data); err != nil {
				return
			}
			flusher.Flush()
		case t := <-tick.C:
			if _, err := fmt.Fprintf(w, "event: heartbeat\ndata: {\"t\":%q}\n\n", t.UTC().Format(time.RFC3339)); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// intParam reads a bounded integer query parameter.
func intParam(r *http.Request, name string, def, lo, hi int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil {
		return def
	}
	return min(max(v, lo), hi)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// statusRecorder captures the response status for logging while still
// supporting streaming.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// WriteHeader records the status code before passing it on.
func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Flush lets SSE work through the recorder.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap supports http.ResponseController.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
