package summarize

import (
	"strings"
	"testing"
	"time"
)

func TestUngrounded(t *testing.T) {
	f := FactsFrom(loadIncident(t, "localized_drop"), time.Minute)
	tests := []struct {
		name string
		text string
		bad  string // comma-joined; "" means grounded
	}{
		{"exact numbers", "checkout_conversion fell 31.8% to 0.0219", ""},
		{"rounded to fewer decimals", "down about 32% (r=-0.9)", ""},
		{"fraction as percent", "conversion was 2.19% vs 3.21%", ""},
		{"counts and durations", "3 anomalies over 46 minutes across 2 metrics; 4 detectors", ""},
		{"identifiers ignored", "api_v2 and p95 and region=eu / channel=mobile", ""},
		{"window clock time", "started at 14:05 UTC on 2026-12-14", ""},
		{"invented percent", "down 45% in eu", "45"},
		{"invented count", "affecting 1,200 orders", "1,200"},
		{"time outside window", "since 09:30", "09:30"},
		{"wrong date", "on 2026-11-02", "2026-11-02"},
		{"over-precise number", "0.02194", "0.02194"},
		{"multiplier", "a 5x drop", "5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(Ungrounded(Summary{Narrative: tt.text}, f), ",")
			if got != tt.bad {
				t.Errorf("Ungrounded(%q) = %q, want %q", tt.text, got, tt.bad)
			}
		})
	}
}
