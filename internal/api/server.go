// Package api exposes the engine over HTTP: a JSON API, a Server-Sent
// Events live stream with resume, Prometheus metrics, health probes, an
// OpenAPI document and the embedded dashboard. See openapi.json for the
// full contract.
package api

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

// MaxBodyBytes limits the size of one ingest request.
const MaxBodyBytes = 16 << 20

//go:embed openapi.json
var openAPISpec []byte

// OpenAPI returns the OpenAPI 3.1 document served at /api/openapi.json.
func OpenAPI() []byte { return openAPISpec }

// Options configures a Server. Zero values select sensible defaults.
type Options struct {
	Static      http.Handler     // dashboard files; nil disables "/" and "/assets/"
	Logger      *slog.Logger     // access and error logs; default slog.Default()
	APIKey      string           // require X-API-Key on /api/* and /metrics when set
	RateLimit   float64          // requests per second per client on /api/*; 0 = unlimited
	Burst       int              // token bucket size; default 2×RateLimit, min 1
	CORSOrigins []string         // allowed cross-origin callers; "*" for any
	Heartbeat   time.Duration    // SSE keep-alive interval; default 15s
	Version     string           // reported by /api/version
	Now         func() time.Time // clock for events without timestamps and limits
	Pprof       http.Handler     // mounted at /debug/pprof/ when set (serve -debug)
}

// Server is the HTTP front end of an Engine.
type Server struct {
	eng     *engine.Engine
	opts    Options
	mux     *http.ServeMux
	handler http.Handler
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
	if opts.Burst <= 0 {
		opts.Burst = max(1, int(2*opts.RateLimit))
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	s := &Server{eng: eng, opts: opts, mux: http.NewServeMux()}
	m := s.mux
	m.HandleFunc("POST /api/ingest", s.ingest)
	m.HandleFunc("GET /api/kpis", s.kpis)
	m.HandleFunc("GET /api/kpis/{name}", s.kpi)
	m.HandleFunc("GET /api/anomalies", s.anomalies)
	m.HandleFunc("GET /api/incidents", s.incidents)
	m.HandleFunc("GET /api/incidents/{id}", s.incident)
	m.HandleFunc("POST /api/incidents/{id}/ack", s.ack)
	m.HandleFunc("POST /api/incidents/{id}/notes", s.note)
	m.HandleFunc("POST /api/incidents/{id}/feedback", s.feedback)
	m.HandleFunc("GET /api/breakdown/{kpi}", s.breakdown)
	m.HandleFunc("GET /api/calibration", s.calibration)
	m.HandleFunc("GET /api/stream", s.stream)
	m.HandleFunc("GET /api/openapi.json", s.openapi)
	m.HandleFunc("GET /api/version", s.version)
	m.HandleFunc("GET /metrics", s.metrics)
	m.HandleFunc("GET /healthz", s.healthz)
	m.HandleFunc("GET /readyz", s.readyz)
	if opts.Static != nil {
		m.Handle("GET /{$}", opts.Static)
		m.Handle("GET /assets/", http.StripPrefix("/assets", opts.Static))
	}
	if opts.Pprof != nil {
		m.Handle("/debug/pprof/", opts.Pprof)
	}
	m.HandleFunc("/api/", s.notFound)

	isAPI := func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/api/") }
	protected := func(r *http.Request) bool {
		return (isAPI(r) && r.URL.Path != "/api/openapi.json" && r.URL.Path != "/api/version") || r.URL.Path == "/metrics"
	}
	limiter := NewRateLimiter(opts.RateLimit, opts.Burst, opts.Now)
	s.handler = Chain(m,
		RequestID(),
		Logger(opts.Logger),
		Recover(opts.Logger),
		CORS(opts.CORSOrigins),
		APIKey(opts.APIKey, protected),
		limiter.Middleware(func(r *http.Request) bool { return isAPI(r) && r.URL.Path != "/api/stream" }),
		Gzip(func(r *http.Request) bool { return r.URL.Path == "/api/stream" }),
	)
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// Serve serves on ln until ctx is cancelled, then shuts down gracefully:
// it stops accepting connections, ends live streams and waits up to
// grace for in-flight requests.
func (s *Server) Serve(ctx context.Context, ln net.Listener, grace time.Duration) error {
	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second, // the event stream clears its own deadline
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		BaseContext:       func(net.Listener) context.Context { return base },
		ErrorLog:          slog.NewLogLogger(s.opts.Logger.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	cancelBase() // ends SSE handlers, which would otherwise hold Shutdown open
	sctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// --------------------------------------------------------------- handlers

// notFound answers unknown /api paths with JSON: 405 with an Allow header
// when the path exists for another method, 404 otherwise.
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	var allow []string
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		if m == r.Method {
			continue
		}
		probe := r.Clone(r.Context())
		probe.Method = m
		if _, pattern := s.mux.Handler(probe); pattern != "/api/" {
			allow = append(allow, m)
		}
	}
	if len(allow) > 0 {
		w.Header().Set("Allow", strings.Join(allow, ", "))
		writeError(w, r, http.StatusMethodNotAllowed, r.Method+" not allowed on "+r.URL.Path)
		return
	}
	writeError(w, r, http.StatusNotFound, "no such endpoint: "+r.Method+" "+r.URL.Path)
}

// ErrorResponse is the body of every error.
type ErrorResponse struct {
	Error     string `json:"error"`
	RequestID string `json:"request_id,omitempty"`
}

func writeError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeJSON(w, status, ErrorResponse{Error: msg, RequestID: RequestIDFrom(r.Context())})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// IngestResponse is the body returned by POST /api/ingest.
type IngestResponse struct {
	Accepted int      `json:"accepted"`
	Rejected int      `json:"rejected"`
	Errors   []string `json:"errors,omitempty"` // first few per-event problems, with line numbers
}

const maxReportedErrors = 10

func (s *Server) ingest(w http.ResponseWriter, r *http.Request) {
	events, err := decodeEvents(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		status := http.StatusBadRequest
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			status = http.StatusRequestEntityTooLarge
		}
		writeError(w, r, status, err.Error())
		return
	}
	now := s.opts.Now().UTC()
	var res IngestResponse
	for i, ev := range events {
		if ev.Time.IsZero() {
			ev.Time = now
		}
		switch err := s.eng.Ingest(ev); {
		case err == nil:
			res.Accepted++
		case errors.Is(err, engine.ErrBackpressure):
			w.Header().Set("Retry-After", "1")
			res.Errors = append(res.Errors, fmt.Sprintf("line %d: ingest queue full; %d events accepted, retry the rest", i+1, res.Accepted))
			writeJSON(w, http.StatusServiceUnavailable, res)
			return
		default:
			res.Rejected++
			if len(res.Errors) < maxReportedErrors {
				res.Errors = append(res.Errors, fmt.Sprintf("line %d: %v", i+1, err))
			}
		}
	}
	writeJSON(w, http.StatusAccepted, res)
}

// decodeEvents reads a JSON array of events or NDJSON (one per line). The
// whole body is parsed before anything is ingested, so a bad line rejects
// the batch with its line number and nothing is half-applied.
func decodeEvents(r io.Reader) ([]stream.Event, error) {
	br := bufio.NewReader(r)
	first, err := peekNonSpace(br)
	if errors.Is(err, io.EOF) {
		return nil, errors.New("empty body")
	}
	if err != nil {
		return nil, err
	}
	if first == '[' {
		var events []stream.Event
		if err := json.NewDecoder(br).Decode(&events); err != nil {
			return nil, fmt.Errorf("invalid JSON array: %w", err)
		}
		return events, nil
	}
	var events []stream.Event
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for line := 1; sc.Scan(); line++ {
		b := bytes.TrimSpace(sc.Bytes())
		if len(b) == 0 {
			continue
		}
		var ev stream.Event
		if err := json.Unmarshal(b, &ev); err != nil {
			return nil, fmt.Errorf("line %d: invalid JSON: %w", line, err)
		}
		events = append(events, ev)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return events, nil
}

func peekNonSpace(br *bufio.Reader) (byte, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return b, br.UnreadByte()
		}
	}
}

// timeRange parses ?from= and ?to= as RFC 3339 or unix seconds.
func timeRange(r *http.Request) (from, to time.Time, err error) {
	parse := func(name string) (time.Time, error) {
		v := r.URL.Query().Get(name)
		if v == "" {
			return time.Time{}, nil
		}
		if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
			return time.Unix(secs, 0).UTC(), nil
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return time.Time{}, fmt.Errorf("%s: want RFC 3339 or unix seconds, got %q", name, v)
		}
		return t, nil
	}
	if from, err = parse("from"); err != nil {
		return
	}
	to, err = parse("to")
	return
}

// intParam reads a bounded integer query parameter.
func intParam(r *http.Request, name string, def, lo, hi int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil {
		return def
	}
	return min(max(v, lo), hi)
}

func (s *Server) kpis(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.eng.Store.KPIs(intParam(r, "points", 180, 1, 100000), from, to))
}

func (s *Server) kpi(w http.ResponseWriter, r *http.Request) {
	from, to, err := timeRange(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	k, ok := s.eng.Store.KPI(r.PathValue("name"), intParam(r, "points", 1440, 1, 100000), from, to)
	if !ok {
		writeError(w, r, http.StatusNotFound, "unknown kpi "+strconv.Quote(r.PathValue("name")))
		return
	}
	writeJSON(w, http.StatusOK, k)
}

func (s *Server) anomalies(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sev := q.Get("severity")
	if sev != "" && model.SeverityRank(sev) == 0 {
		writeError(w, r, http.StatusBadRequest, "severity must be minor, major or critical")
		return
	}
	writeJSON(w, http.StatusOK, s.eng.Store.Anomalies(store.AnomalyQuery{
		Limit: intParam(r, "limit", 50, 1, 500), KPI: q.Get("kpi"), MinSeverity: sev}))
}

func (s *Server) incidents(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	switch status {
	case "", "active", model.StatusOpen, model.StatusAcknowledged, model.StatusResolved, model.StatusDismissed:
	default:
		writeError(w, r, http.StatusBadRequest, "status must be active, open, acknowledged, resolved or dismissed")
		return
	}
	writeJSON(w, http.StatusOK, s.eng.Store.Incidents(status))
}

func (s *Server) incident(w http.ResponseWriter, r *http.Request) {
	inc, ok := s.eng.Store.Incident(r.PathValue("id"))
	if !ok {
		writeError(w, r, http.StatusNotFound, "unknown incident "+strconv.Quote(r.PathValue("id")))
		return
	}
	writeJSON(w, http.StatusOK, inc)
}

// AckRequest is the body of POST /api/incidents/{id}/ack and /notes.
type AckRequest struct {
	By   string `json:"by"`
	Note string `json:"note"`
}

// FeedbackRequest is the body of POST /api/incidents/{id}/feedback.
type FeedbackRequest struct {
	Label string `json:"label"` // true_positive | false_positive
	By    string `json:"by"`
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, r, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func commandResult(w http.ResponseWriter, r *http.Request, inc model.Incident, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, inc)
	case errors.Is(err, engine.ErrNotFound):
		writeError(w, r, http.StatusNotFound, err.Error())
	case errors.Is(err, model.ErrInvalidLabel):
		writeError(w, r, http.StatusBadRequest, err.Error())
	case errors.Is(err, engine.ErrNotRunning), errors.Is(err, context.DeadlineExceeded):
		writeError(w, r, http.StatusServiceUnavailable, err.Error())
	default:
		writeError(w, r, http.StatusInternalServerError, err.Error())
	}
}

func commandCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), 5*time.Second)
}

func (s *Server) ack(w http.ResponseWriter, r *http.Request) {
	var req AckRequest
	if !decodeBody(w, r, &req) {
		return
	}
	ctx, cancel := commandCtx(r)
	defer cancel()
	inc, err := s.eng.Acknowledge(ctx, r.PathValue("id"), req.By, req.Note)
	commandResult(w, r, inc, err)
}

func (s *Server) note(w http.ResponseWriter, r *http.Request) {
	var req AckRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Note) == "" {
		writeError(w, r, http.StatusBadRequest, "note must not be empty")
		return
	}
	ctx, cancel := commandCtx(r)
	defer cancel()
	inc, err := s.eng.AddNote(ctx, r.PathValue("id"), req.By, req.Note)
	commandResult(w, r, inc, err)
}

func (s *Server) feedback(w http.ResponseWriter, r *http.Request) {
	var req FeedbackRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Label != model.LabelTruePositive && req.Label != model.LabelFalsePositive {
		writeError(w, r, http.StatusBadRequest, model.ErrInvalidLabel.Error())
		return
	}
	ctx, cancel := commandCtx(r)
	defer cancel()
	inc, err := s.eng.Feedback(ctx, r.PathValue("id"), req.Label, req.By)
	commandResult(w, r, inc, err)
}

func (s *Server) breakdown(w http.ResponseWriter, r *http.Request) {
	b, err := s.eng.Breakdown(r.PathValue("kpi"), r.URL.Query().Get("dim"))
	if err != nil {
		writeError(w, r, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, b)
}

// CalibrationEntry is one KPI's feedback state in GET /api/calibration.
type CalibrationEntry struct {
	engine.CalibrationStats
	Threshold float64 `json:"threshold"` // effective |z| threshold
}

func (s *Server) calibration(w http.ResponseWriter, _ *http.Request) {
	base := s.eng.Config().Detector.Threshold
	out := []CalibrationEntry{}
	for _, c := range s.eng.Calibration() {
		out = append(out, CalibrationEntry{CalibrationStats: c, Threshold: base * c.Multiplier})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) openapi(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(openAPISpec)
}

func (s *Server) version(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": s.opts.Version})
}

func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = s.eng.Metrics.WritePrometheus(w)
}

// healthz is the liveness probe: the process is up and serving HTTP.
func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": s.opts.Version})
}

// readyz is the readiness probe: the engine loop is running.
func (s *Server) readyz(w http.ResponseWriter, _ *http.Request) {
	m := s.eng.Metrics
	body := map[string]any{
		"engine_running": s.eng.Ready(),
		"last_bucket":    m.LastBucket.Load(),
		"queue_length":   m.QueueLength.Load(),
		"subscribers":    s.eng.Hub.Subscribers(),
		"persistent":     s.eng.Store.Persistent(),
	}
	if !s.eng.Ready() {
		body["status"] = "not ready"
		writeJSON(w, http.StatusServiceUnavailable, body)
		return
	}
	body["status"] = "ready"
	writeJSON(w, http.StatusOK, body)
}

// stream relays live events as Server-Sent Events: "bucket" after every
// analysed window, "incident" whenever an incident changes, "heartbeat"
// every Heartbeat, and "reset" when a resuming client missed more than
// the replay buffer holds (it should then reload over the JSON API).
// Clients resume with the Last-Event-ID header or ?last_event_id=.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{}) // long-lived: no server write timeout
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	// Subscribe before replaying so nothing published in between is lost;
	// duplicates are skipped by ID.
	msgs, cancel := s.eng.Hub.Subscribe(256)
	defer cancel()
	last := r.Header.Get("Last-Event-ID")
	if last == "" {
		last = r.URL.Query().Get("last_event_id")
	}
	if _, err := fmt.Fprint(w, "retry: 3000\n\n"); err != nil {
		return
	}
	var sent uint64
	write := func(m engine.Message) error {
		if m.ID <= sent {
			return nil
		}
		sent = m.ID
		_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", m.ID, m.Event, m.Data)
		return err
	}
	if id, err := strconv.ParseUint(last, 10, 64); err == nil {
		replay, complete := s.eng.Hub.Since(id)
		if !complete {
			if _, err := fmt.Fprintf(w, "event: reset\ndata: {\"last_id\":%d}\n\n", s.eng.Hub.LastID()); err != nil {
				return
			}
		}
		sent = id
		for _, m := range replay {
			if err := write(m); err != nil {
				return
			}
		}
	} else {
		sent = s.eng.Hub.LastID()
		if _, err := fmt.Fprintf(w, "id: %d\nevent: hello\ndata: {\"last_id\":%d}\n\n", sent, sent); err != nil {
			return
		}
	}
	if err := rc.Flush(); err != nil {
		return
	}

	tick := time.NewTicker(s.opts.Heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case m := <-msgs:
			if err := write(m); err != nil {
				return
			}
			_ = rc.Flush()
		case t := <-tick.C:
			if _, err := fmt.Fprintf(w, "event: heartbeat\ndata: {\"t\":%q}\n\n", t.UTC().Format(time.RFC3339)); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}
