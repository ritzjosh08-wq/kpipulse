// Package summarize turns an incident into a short plain-English summary
// for the on-call engineer.
//
// Every summarizer works from IncidentFacts, a compact and deterministic
// view of the incident (no raw series), so the same incident always gives
// the same input. TemplateSummarizer is always available and needs no
// network. ClaudeSummarizer asks the Claude API and falls back to the
// template whenever the answer is unusable or not grounded in the facts.
package summarize

import (
	"context"
	"time"
)

// Summarizer writes a Summary of an incident.
type Summarizer interface {
	Summarize(ctx context.Context, in IncidentFacts) (Summary, error)
}

// Summary sources.
const (
	SourceClaude   = "claude"
	SourceTemplate = "template"
)

// Summary is what the on-call engineer reads first.
type Summary struct {
	Headline        string    `json:"headline"`
	Narrative       string    `json:"narrative"`
	LikelyCause     string    `json:"likely_cause"`
	SuggestedChecks []string  `json:"suggested_checks"`
	Source          string    `json:"source"`          // "claude" or "template"
	Model           string    `json:"model,omitempty"` // set when Source is "claude"
	GeneratedAt     time.Time `json:"generated_at"`
	// FactsHash identifies the facts the summary was written from; a
	// summary is stale once the incident's facts hash changes.
	FactsHash string `json:"facts_hash"`
}
