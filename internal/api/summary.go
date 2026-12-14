package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

// incidentView is an incident as the API returns it: the incident plus
// its current summary.
type incidentView struct {
	model.Incident
	Summary *summarize.Summary `json:"summary,omitempty"`
}

// summaryResponse is GET /api/incidents/{id}/summary.
type summaryResponse struct {
	IncidentID string            `json:"incident_id"`
	Summary    summarize.Summary `json:"summary"`
	// Pending: an AI summary is being written and will arrive as an SSE
	// "summary" event.
	Pending bool `json:"pending"`
	// Stale: the summary describes earlier facts of the incident (AI
	// summaries refresh at most every few minutes unless the headline
	// changes); the numbers may have moved since.
	Stale     bool   `json:"stale"`
	AIEnabled bool   `json:"ai_enabled"`
	Model     string `json:"model,omitempty"`
}

func (s *Server) facts(in model.Incident) summarize.IncidentFacts {
	return summarize.FactsFrom(&in, s.opts.Config.Bucket.D())
}

// view attaches the summary. With request set, a missing AI summary is
// queued; lists pass false so browsing old incidents costs nothing.
func (s *Server) view(in model.Incident, request bool) incidentView {
	v := incidentView{Incident: in}
	if s.opts.Summaries == nil {
		return v
	}
	var sum summarize.Summary
	if request {
		sum, _ = s.opts.Summaries.Summary(s.facts(in))
	} else {
		sum = s.opts.Summaries.Peek(s.facts(in))
	}
	v.Summary = &sum
	return v
}

func (s *Server) views(ins []model.Incident) []incidentView {
	out := make([]incidentView, len(ins))
	for i, in := range ins {
		out[i] = s.view(in, false)
	}
	return out
}

func (s *Server) getSummary(w http.ResponseWriter, r *http.Request) {
	if s.opts.Summaries == nil {
		writeError(w, r, http.StatusNotFound, "summaries are not enabled")
		return
	}
	in, ok := s.opts.Alerts.Get(r.PathValue("id"))
	if !ok {
		writeError(w, r, http.StatusNotFound, "incident not found")
		return
	}
	f := s.facts(in)
	sum, pending := s.opts.Summaries.Summary(f)
	writeJSON(w, http.StatusOK, summaryResponse{IncidentID: in.ID, Summary: sum, Pending: pending, Stale: sum.FactsHash != f.Hash(),
		AIEnabled: s.opts.Summaries.AIEnabled(), Model: s.opts.Summaries.Model()})
}

func (s *Server) regenerateSummary(w http.ResponseWriter, r *http.Request) {
	svc := s.opts.Summaries
	if svc == nil {
		writeError(w, r, http.StatusNotFound, "summaries are not enabled")
		return
	}
	in, ok := s.opts.Alerts.Get(r.PathValue("id"))
	if !ok {
		writeError(w, r, http.StatusNotFound, "incident not found")
		return
	}
	if !svc.AIEnabled() {
		writeError(w, r, http.StatusConflict, summarize.ErrNoAI.Error())
		return
	}
	if s.public() && svc.Remaining() == 0 {
		w.Header().Set("Retry-After", "600")
		writeError(w, r, http.StatusTooManyRequests, "public demo: the hourly AI summary budget is spent; template summaries still work")
		return
	}
	if ok, retry, why := s.regens.Allow(clientIP(r)); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeError(w, r, http.StatusTooManyRequests, why)
		return
	}
	err := svc.Regenerate(s.facts(in))
	switch {
	case errors.Is(err, summarize.ErrPending):
		writeError(w, r, http.StatusConflict, err.Error())
	case errors.Is(err, summarize.ErrQueueFull):
		w.Header().Set("Retry-After", "10")
		writeError(w, r, http.StatusServiceUnavailable, err.Error())
	case err != nil:
		writeError(w, r, http.StatusInternalServerError, err.Error())
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"incident_id": in.ID, "pending": true})
	}
}

// regenGuard limits regeneration: per client every 30 s (2 min in public
// mode) and in total per hour.
func regenGuard(public bool, now func() time.Time) *TriggerGuard {
	g := NewTriggerGuard(30*time.Second, 120, now)
	if public {
		g = NewTriggerGuard(2*time.Minute, 10, now)
	}
	g.what = "summary regeneration"
	return g
}
