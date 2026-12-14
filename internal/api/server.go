// Package api serves KPI Pulse over HTTP: a JSON REST API, a Server-Sent
// Events stream with Last-Event-ID resume, health probes and the embedded
// dashboard, behind a middleware chain:
//
//	RequestID -> RealIP -> SecurityHeaders -> Logger -> Recover -> CORS ->
//	BearerAuth -> RateLimit -> Gzip -> mux
//
// In public mode (config.Public) data can only come from the demo
// generator, incident triggers are throttled and limits are tighter.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/demo"
	"github.com/ritzjosh08-wq/kpipulse/internal/ingest"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

// Options wire the server to the rest of the system.
type Options struct {
	Config    config.Config
	Store     *store.Store
	Alerts    *alert.Manager
	Ingest    ingest.Submitter
	Ready     func() bool
	Hub       *Hub
	Metrics   http.Handler // GET /metrics; nil: not served
	Pprof     http.Handler // mounted at /debug/pprof/ when non-nil
	Static    fs.FS        // dashboard; nil: not served
	Logger    *slog.Logger
	Version   string
	Heartbeat time.Duration // SSE keep-alive (default 15s)
	Demo      *demo.Runner  // demo mode controls; nil: /api/demo is 404
	// Warming reports that the demo is still generating its history;
	// /readyz answers 503 meanwhile so the UI can show "waking up".
	Warming func() bool
	Now     func() time.Time
	// Summaries serves incident summaries; nil: no summary field or routes.
	Summaries *summarize.Service
}

// Server is the HTTP front end.
type Server struct {
	opts Options
	mux  *http.ServeMux
	h    http.Handler
	// base is cancelled when shutdown begins, ending SSE streams so that
	// http.Server.Shutdown does not wait for them.
	base   context.Context
	cancel context.CancelFunc

	started  time.Time
	streams  atomic.Int64  // open /api/stream connections
	triggers *TriggerGuard // public mode only
	regens   *TriggerGuard // summary regeneration
}

// New builds the server and its routes.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = 15 * time.Second
	}
	if opts.Ready == nil {
		opts.Ready = func() bool { return true }
	}
	if opts.Hub == nil {
		opts.Hub = NewHub(512)
	}
	if opts.Warming == nil {
		opts.Warming = func() bool { return false }
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{opts: opts, mux: http.NewServeMux(), started: opts.Now()}
	if pc := opts.Config.Public; pc.Enabled {
		s.triggers = NewTriggerGuard(pc.TriggerCooldown.D(), pc.TriggerPerHour, opts.Now)
	}
	s.regens = regenGuard(s.public(), opts.Now)
	s.base, s.cancel = context.WithCancel(context.Background())
	s.routes()
	isStream := func(r *http.Request) bool { return r.URL.Path == "/api/stream" }
	protected := func(r *http.Request) bool {
		return strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/version" ||
			r.URL.Path == "/metrics" && !(opts.Static != nil && wantsHTML(r)) ||
			strings.HasPrefix(r.URL.Path, "/debug/")
	}
	limited := func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/api/") && !isStream(r) }
	sc := opts.Config.Server
	s.h = Chain(s.mux,
		RequestID(),
		RealIP(sc.TrustProxy),
		SecurityHeaders(),
		Logger(opts.Logger),
		Recover(opts.Logger),
		CORS(sc.CORSOrigins),
		BearerAuth(sc.AuthToken, protected),
		NewRateLimiter(sc.RateLimit, sc.Burst, nil).Middleware(limited),
		Gzip(isStream),
	)
	return s
}

// Handler returns the root handler with all middleware.
func (s *Server) Handler() http.Handler { return s.h }

// Hub returns the event hub.
func (s *Server) Hub() *Hub { return s.opts.Hub }

func (s *Server) routes() {
	m := s.mux
	if s.public() {
		m.HandleFunc("POST /api/ingest", s.forbidden("ingestion is disabled on the public demo: data comes from the built-in generator"))
	} else {
		m.Handle("POST /api/ingest", ingest.Handler(s.opts.Ingest))
	}
	m.HandleFunc("GET /api/kpis", s.listKPIs)
	m.HandleFunc("GET /api/kpis/{name}", s.getKPI)
	m.HandleFunc("GET /api/kpis/{name}/series", s.getSeries)
	m.HandleFunc("GET /api/anomalies", s.listAnomalies)
	m.HandleFunc("GET /api/incidents", s.listIncidents)
	m.HandleFunc("GET /api/incidents/{id}", s.getIncident)
	m.HandleFunc("POST /api/incidents/{id}/ack", s.ackIncident)
	m.HandleFunc("POST /api/incidents/{id}/resolve", s.resolveIncident)
	m.HandleFunc("GET /api/incidents/{id}/summary", s.getSummary)
	m.HandleFunc("POST /api/incidents/{id}/summary:regenerate", s.regenerateSummary)
	m.HandleFunc("GET /api/stream", s.stream)
	if s.opts.Demo != nil {
		m.HandleFunc("GET /api/demo", s.demoStatus)
		m.HandleFunc("POST /api/demo/start", s.demoStart)
		if s.public() {
			m.HandleFunc("POST /api/demo/stop", s.forbidden("the public demo cannot be stopped"))
		} else {
			m.HandleFunc("POST /api/demo/stop", s.demoStop)
		}
		m.HandleFunc("POST /api/demo/incident", s.demoIncident)
	}
	m.HandleFunc("GET /api/version", s.version)
	m.HandleFunc("/api/", s.notFound)
	m.HandleFunc("GET /healthz", s.healthz)
	m.HandleFunc("GET /readyz", s.readyz)
	var app *spa
	if s.opts.Static != nil {
		app = newSPA(s.opts.Static)
	}
	if s.opts.Metrics != nil {
		m.Handle("GET /metrics", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if app != nil && wantsHTML(r) {
				app.serveIndex(w, r)
				return
			}
			s.opts.Metrics.ServeHTTP(w, r)
		}))
	}
	if s.opts.Pprof != nil {
		m.Handle("/debug/pprof/", s.opts.Pprof)
	}
	if app != nil {
		// "/" rather than "GET /": a method-specific root would conflict
		// with the "/api/" catch-all.
		m.Handle("/", app)
	}
}

// notFound answers unknown /api paths with JSON: 405 and Allow when the
// path exists for another method, 404 otherwise. (A "/api/" catch-all
// would otherwise shadow the mux's own 405.)
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	var allow []string
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if method == r.Method {
			continue
		}
		probe := r.Clone(r.Context())
		probe.Method = method
		if _, pattern := s.mux.Handler(probe); pattern != "" && pattern != "/api/" {
			allow = append(allow, method)
		}
	}
	if len(allow) > 0 {
		w.Header().Set("Allow", strings.Join(allow, ", "))
		writeError(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeError(w, r, http.StatusNotFound, "not found")
}

// kpiView is a metric in API responses.
type kpiView struct {
	store.MetricInfo
	Detectors []string `json:"detectors"`
	Related   []string `json:"related,omitempty"`
	Better    string   `json:"better,omitempty"`
	// Yesterday is the value 24 hours before Last (null when not kept), for
	// day-over-day deltas.
	Yesterday model.Num `json:"yesterday"`
}

func (s *Server) kpi(info store.MetricInfo) kpiView {
	mc := s.opts.Config.Metric(info.Name)
	if info.Description == "" {
		info.Description = mc.Description
	}
	if info.Unit == "" {
		info.Unit = mc.Unit
	}
	v := kpiView{MetricInfo: info, Detectors: s.opts.Config.DetectorsFor(info.Name), Related: mc.Related, Better: mc.Better, Yesterday: model.NaN()}
	if step := s.opts.Config.Bucket.D(); !info.Last.TS.IsZero() && step > 0 {
		v.Yesterday = model.Num(s.opts.Store.Values(info.Name, info.Last.TS.Add(-24*time.Hour), step, 1)[0])
	}
	return v
}

func (s *Server) listKPIs(w http.ResponseWriter, r *http.Request) {
	infos := s.opts.Store.Metrics()
	views := make([]kpiView, 0, len(infos))
	for _, i := range infos {
		views = append(views, s.kpi(i))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bucket":    s.opts.Config.Bucket.D().String(),
		"detectors": config.KnownDetectors,
		"metrics":   views,
	})
}

func (s *Server) getKPI(w http.ResponseWriter, r *http.Request) {
	info, ok := s.opts.Store.Info(r.PathValue("name"))
	if !ok {
		writeError(w, r, http.StatusNotFound, "unknown metric "+strconv.Quote(r.PathValue("name")))
		return
	}
	writeJSON(w, http.StatusOK, s.kpi(info))
}

func (s *Server) getSeries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var sq store.SeriesQuery
	var err error
	if sq.From, err = parseTime(q.Get("from")); err != nil {
		writeError(w, r, http.StatusBadRequest, "from: "+err.Error())
		return
	}
	if sq.To, err = parseTime(q.Get("to")); err != nil {
		writeError(w, r, http.StatusBadRequest, "to: "+err.Error())
		return
	}
	if v := q.Get("step"); v != "" {
		if sq.Step, err = time.ParseDuration(v); err != nil || sq.Step < 0 {
			writeError(w, r, http.StatusBadRequest, "step: want a duration such as 5m")
			return
		}
	}
	if sq.Limit, err = intParam(q.Get("limit"), 0, 100000); err != nil {
		writeError(w, r, http.StatusBadRequest, "limit: "+err.Error())
		return
	}
	if sq.MaxPoints, err = intParam(q.Get("max_points"), 0, 100000); err != nil {
		writeError(w, r, http.StatusBadRequest, "max_points: "+err.Error())
		return
	}
	sq.Detector = q.Get("detector")
	if sq.Detector != "" && !contains(config.KnownDetectors, sq.Detector) && sq.Detector != "ensemble" {
		writeError(w, r, http.StatusBadRequest, "detector: unknown "+strconv.Quote(sq.Detector))
		return
	}
	if sq.Detector == "ensemble" {
		sq.Detector = ""
	}
	series, ok := s.opts.Store.Series(r.PathValue("name"), sq)
	if !ok {
		writeError(w, r, http.StatusNotFound, "unknown metric "+strconv.Quote(r.PathValue("name")))
		return
	}
	writeJSON(w, http.StatusOK, series)
}

func (s *Server) listAnomalies(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	aq := store.AnomalyQuery{Metric: q.Get("metric")}
	var err error
	if aq.Limit, err = intParam(q.Get("limit"), 100, 1000); err != nil {
		writeError(w, r, http.StatusBadRequest, "limit: "+err.Error())
		return
	}
	if aq.MinSeverity, err = model.ParseSeverity(q.Get("severity")); err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if aq.Since, err = parseTime(q.Get("since")); err != nil {
		writeError(w, r, http.StatusBadRequest, "since: "+err.Error())
		return
	}
	out := s.opts.Store.Anomalies(aq)
	if out == nil {
		out = []model.Anomaly{}
	}
	writeJSON(w, http.StatusOK, out)
}

var incidentStates = []string{"", "active", string(model.StateOpen), string(model.StateAcknowledged), string(model.StateResolved)}

func (s *Server) listIncidents(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	if !contains(incidentStates, state) {
		writeError(w, r, http.StatusBadRequest, "state: want active, open, acknowledged or resolved")
		return
	}
	limit, err := intParam(r.URL.Query().Get("limit"), 100, 1000)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, "limit: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.views(s.opts.Alerts.List(state, limit)))
}

func (s *Server) getIncident(w http.ResponseWriter, r *http.Request) {
	in, ok := s.opts.Alerts.Get(r.PathValue("id"))
	if !ok {
		writeError(w, r, http.StatusNotFound, "incident not found")
		return
	}
	writeJSON(w, http.StatusOK, s.view(in, true))
}

type actionBody struct {
	By   string `json:"by"`
	Note string `json:"note"`
}

func readAction(w http.ResponseWriter, r *http.Request) (actionBody, bool) {
	var b actionBody
	body := http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(body).Decode(&b); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, r, http.StatusBadRequest, "body: "+err.Error())
		return b, false
	}
	if len(b.By) > 100 || len(b.Note) > 2000 {
		writeError(w, r, http.StatusBadRequest, "by or note too long")
		return b, false
	}
	return b, true
}

func (s *Server) ackIncident(w http.ResponseWriter, r *http.Request) {
	b, ok := readAction(w, r)
	if !ok {
		return
	}
	in, err := s.opts.Alerts.Ack(r.PathValue("id"), b.By, b.Note)
	switch {
	case errors.Is(err, alert.ErrNotFound):
		writeError(w, r, http.StatusNotFound, "incident not found")
	case errors.Is(err, alert.ErrResolved):
		writeError(w, r, http.StatusConflict, "incident already resolved")
	default:
		writeJSON(w, http.StatusOK, in)
	}
}

func (s *Server) resolveIncident(w http.ResponseWriter, r *http.Request) {
	b, ok := readAction(w, r)
	if !ok {
		return
	}
	if b.By == "" {
		b.By = "anonymous"
	}
	in, err := s.opts.Alerts.Resolve(r.PathValue("id"), b.By)
	if errors.Is(err, alert.ErrNotFound) {
		writeError(w, r, http.StatusNotFound, "incident not found")
		return
	}
	writeJSON(w, http.StatusOK, in)
}

// stream serves Server-Sent Events. It subscribes before replaying, so no
// message published in between is lost, and skips replayed IDs it then
// receives again. A client resuming with Last-Event-ID (or ?last_event_id=,
// which EventSource reconnects cannot set as a header) gets the missed
// messages, or a "reset" event when they are no longer remembered.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, r, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	if max := s.opts.Config.Server.MaxStreamClients; max > 0 {
		if n := s.streams.Add(1); n > int64(max) {
			s.streams.Add(-1)
			w.Header().Set("Retry-After", "30")
			writeError(w, r, http.StatusServiceUnavailable, "too many live viewers right now; retry shortly")
			return
		}
		defer s.streams.Add(-1)
	}
	hub := s.opts.Hub
	ch, unsubscribe := hub.Subscribe(256)
	defer unsubscribe()
	// A client that stops reading would block a write forever, and with it
	// shutdown: every write gets a deadline, and shutdown expires it.
	// The mutex keeps a late extend from undoing shutdown's expiry.
	rc := http.NewResponseController(w)
	var dl sync.Mutex
	closing := false
	stopUnblock := context.AfterFunc(s.base, func() {
		dl.Lock()
		closing = true
		_ = rc.SetWriteDeadline(time.Now())
		dl.Unlock()
	})
	defer stopUnblock()
	extend := func() {
		dl.Lock()
		if !closing {
			_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		}
		dl.Unlock()
	}
	extend()

	last := r.Header.Get("Last-Event-ID")
	if last == "" {
		last = r.URL.Query().Get("last_event_id")
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 2000\n\n")
	send := func(m Message) bool {
		_, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", m.ID, m.Event, m.Data)
		return err == nil
	}
	var sent uint64
	if last != "" {
		id, err := strconv.ParseUint(last, 10, 64)
		replay, complete := hub.Since(id)
		if err != nil || !complete {
			fmt.Fprintf(w, "event: reset\ndata: {\"last_id\":%d}\n\n", hub.LastID())
		} else {
			for _, m := range replay {
				if !send(m) {
					return
				}
				sent = m.ID
			}
		}
	}
	fmt.Fprintf(w, "event: hello\ndata: {\"last_id\":%d,\"version\":%q}\n\n", hub.LastID(), s.opts.Version)
	flusher.Flush()

	beat := time.NewTicker(s.opts.Heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.base.Done():
			return
		case m := <-ch:
			if m.ID <= sent {
				continue
			}
			extend()
			if !send(m) {
				return
			}
			sent = m.ID
			// drain what is already queued before flushing once
			for n := len(ch); n > 0; n-- {
				m = <-ch
				if m.ID > sent && send(m) {
					sent = m.ID
				}
			}
			flusher.Flush()
		case <-beat.C:
			extend()
			fmt.Fprintf(w, "event: heartbeat\ndata: {\"ts\":%q}\n\n", time.Now().UTC().Format(time.RFC3339))
			flusher.Flush()
		}
	}
}

// Serve runs the server on ln until ctx is cancelled, then shuts down
// gracefully: SSE streams end first, in-flight requests get grace to
// finish.
func (s *Server) Serve(ctx context.Context, ln net.Listener, grace time.Duration) error {
	// http.Server.Shutdown only counts a connection that has not sent a
	// request yet as idle after 5 seconds; browsers open such connections
	// speculatively. Track them and close them at shutdown instead.
	var mu sync.Mutex
	fresh := map[net.Conn]struct{}{}
	srv := &http.Server{
		Handler:           s.h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.opts.Logger.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return s.base },
		ConnState: func(c net.Conn, st http.ConnState) {
			mu.Lock()
			if st == http.StateNew {
				fresh[c] = struct{}{}
			} else {
				delete(fresh, c)
			}
			mu.Unlock()
		},
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	s.cancel()
	sctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	go func() {
		// let in-flight request headers arrive, then drop silent connections
		t := time.NewTimer(min(grace/4, 250*time.Millisecond))
		defer t.Stop()
		select {
		case <-sctx.Done():
		case <-t.C:
		}
		mu.Lock()
		for c := range fresh {
			_ = c.Close()
		}
		mu.Unlock()
	}()
	if err := srv.Shutdown(sctx); err != nil {
		// grace is over: drop whatever is still open rather than overrun
		// the platform's kill timeout
		s.opts.Logger.Warn("forcing connections closed after grace period", "grace", grace, "err", err)
		_ = srv.Close()
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":{"code":"internal","message":"encoding failed"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(b, '\n'))
}

// ErrorBody is the JSON shape of every API error:
//
//	{"error":{"code":"not_found","message":"incident not found"},"request_id":"5f2c…"}
//
// code is stable and machine-readable; message is for people; request_id
// matches the X-Request-ID header and the server log line.
type ErrorBody struct {
	Error     ErrorDetail `json:"error"`
	RequestID string      `json:"request_id,omitempty"`
}

// ErrorDetail is the error inside an ErrorBody.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ErrorCode maps an HTTP status to the error code clients switch on.
func ErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusRequestEntityTooLarge:
		return "payload_too_large"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "unavailable"
	}
	if status >= 500 {
		return "internal"
	}
	return "error"
}

func writeError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	writeJSON(w, status, ErrorBody{Error: ErrorDetail{Code: ErrorCode(status), Message: msg}, RequestID: RequestIDFrom(r.Context())})
}

// parseTime accepts RFC 3339 or unix seconds; "" is the zero time.
func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Unix(n, 0).UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return t, errors.New("want RFC 3339 or unix seconds")
	}
	return t, nil
}

func intParam(s string, def, maxV int) (int, error) {
	if s == "" {
		return def, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, errors.New("want a non-negative integer")
	}
	return min(n, maxV), nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// demoStatus serves GET /api/demo.
func (s *Server) demoStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.opts.Demo.Status())
}

// demoStart serves POST /api/demo/start: the built-in generator starts
// streaming (26h of history first, then compressed live time).
func (s *Server) demoStart(w http.ResponseWriter, r *http.Request) {
	s.opts.Demo.Start()
	writeJSON(w, http.StatusAccepted, s.opts.Demo.Status())
}

// demoStop serves POST /api/demo/stop.
func (s *Server) demoStop(w http.ResponseWriter, r *http.Request) {
	s.opts.Demo.Stop()
	writeJSON(w, http.StatusOK, s.opts.Demo.Status())
}

// demoIncident serves POST /api/demo/incident {"scenario": "payment-outage"}.
func (s *Server) demoIncident(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scenario string `json:"scenario"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeError(w, r, http.StatusBadRequest, "body: "+err.Error())
			return
		}
	}
	if req.Scenario == "" {
		req.Scenario = "payment-outage"
	}
	if s.triggers != nil {
		if ok, retry, why := s.triggers.Allow(clientIP(r)); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			writeError(w, r, http.StatusTooManyRequests, "public demo: "+why)
			return
		}
	}
	inc, err := s.opts.Demo.Trigger(req.Scenario)
	switch {
	case errors.Is(err, demo.ErrNotRunning):
		writeError(w, r, http.StatusConflict, "demo mode is not running: start it first")
		return
	case err != nil:
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, inc)
}

func (s *Server) public() bool { return s.opts.Config.Public.Enabled }

// forbidden answers 403 with msg, for endpoints public mode switches off.
func (s *Server) forbidden(msg string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { writeError(w, r, http.StatusForbidden, msg) }
}

// buildInfo is GET /api/version: what the dashboard needs to know about
// this server before it renders (public banner, demo controls).
type buildInfo struct {
	Version string `json:"version"`
	Public  bool   `json:"public_mode"`
	Demo    bool   `json:"demo_available"`
}

func (s *Server) version(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, buildInfo{Version: s.opts.Version, Public: s.public(), Demo: s.opts.Demo != nil})
}

// healthz is liveness: the process serves HTTP.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": s.opts.Version,
		"uptime_seconds": int(s.opts.Now().Sub(s.started).Seconds())})
}

// readyz is readiness: the pipeline runs and, in demo mode, the generated
// history is in, so charts are not empty. 503 otherwise, with the reason.
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	pipeline, warming := s.opts.Ready(), s.opts.Warming()
	body := map[string]any{"pipeline": "stopped", "detectors": "warm", "status": "ready"}
	if pipeline {
		body["pipeline"] = "running"
	}
	if warming {
		body["detectors"] = "warming"
	}
	if s.opts.Demo != nil {
		st := s.opts.Demo.Status()
		switch {
		case st.WarmingUp:
			body["demo"] = "backfilling"
		case st.Running:
			body["demo"] = "live"
		default:
			body["demo"] = "off"
		}
	}
	code := http.StatusOK
	switch {
	case !pipeline:
		body["status"], code = "not ready", http.StatusServiceUnavailable
	case warming:
		body["status"], code = "warming", http.StatusServiceUnavailable
	}
	if code != http.StatusOK {
		w.Header().Set("Retry-After", "2")
	}
	writeJSON(w, code, body)
}
