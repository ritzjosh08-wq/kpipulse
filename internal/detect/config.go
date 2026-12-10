// Package detect contains streaming anomaly detectors for a single time
// series and an Ensemble that combines them by voting.
//
// Three detectors look at each new point from different angles:
//
//   - HoltWinters: exponential smoothing of level, trend and (optionally)
//     an additive seasonal cycle. Gives a forecast, a band and a z-score.
//   - MAD: median and median absolute deviation over a sliding window.
//     Robust to outliers already in the window.
//   - CUSUM: cumulative sum of z-scores. Catches small persistent shifts
//     that no single point would reveal.
//
// A point is anomalous when at least MinVotes detectors agree on the
// direction. A Calibrator turns user feedback into per-KPI thresholds.
package detect

import (
	"fmt"
	"math"
	"strings"
)

// minStd prevents division by zero on perfectly flat series.
const minStd = 1e-9

// Config tunes the detectors. Zero fields are replaced by WithDefaults.
type Config struct {
	Threshold    float64 `json:"threshold"`     // |z| needed for a vote
	Warmup       int     `json:"warmup"`        // residuals observed before scoring
	Alpha        float64 `json:"alpha"`         // level smoothing
	Beta         float64 `json:"beta"`          // trend smoothing
	Gamma        float64 `json:"gamma"`         // seasonal smoothing
	SeasonLength int     `json:"season_length"` // points per cycle; 0 disables seasonality
	MADWindow    int     `json:"mad_window"`    // points in the MAD ring buffer
	CUSUMK       float64 `json:"cusum_k"`       // CUSUM slack per step, in std units
	CUSUMH       float64 `json:"cusum_h"`       // CUSUM decision threshold
	MinVotes     int     `json:"min_votes"`     // detectors that must agree
	MaxHold      int     `json:"max_hold"`      // anomalies before re-baselining
	RelStdFloor  float64 `json:"rel_std_floor"` // std >= RelStdFloor * |forecast|
}

// WithDefaults returns a copy of c with every zero field set to its default.
// SeasonLength stays 0 (off) unless set.
func (c Config) WithDefaults() Config {
	def := func(v *float64, d float64) {
		if *v <= 0 {
			*v = d
		}
	}
	defInt := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.Threshold, 3.5)
	defInt(&c.Warmup, 15)
	def(&c.Alpha, 0.25)
	def(&c.Beta, 0.02)
	def(&c.Gamma, 0.1)
	defInt(&c.MADWindow, 30)
	def(&c.CUSUMK, 0.5)
	def(&c.CUSUMH, 6)
	defInt(&c.MinVotes, 2)
	defInt(&c.MaxHold, 30)
	def(&c.RelStdFloor, 0.002)
	c.SeasonLength = max(c.SeasonLength, 0)
	return c
}

// Validate reports settings that are out of range after defaults.
func (c Config) Validate() error {
	switch {
	case c.Alpha > 1 || c.Beta > 1 || c.Gamma > 1:
		return fmt.Errorf("detector smoothing factors must be in (0, 1]")
	case c.MinVotes > 3:
		return fmt.Errorf("detector min_votes %d exceeds the 3 detectors", c.MinVotes)
	}
	return nil
}

// Direction restricts which deviations count as anomalies.
type Direction string

// Allowed directions. Revenue dropping is bad; revenue spiking usually isn't.
const (
	// Both flags spikes and drops.
	Both Direction = "both"
	// Up flags only values above expectation.
	Up Direction = "up"
	// Down flags only values below expectation.
	Down Direction = "down"
)

// ParseDirection converts a config string ("" means both).
func ParseDirection(s string) (Direction, error) {
	switch Direction(strings.ToLower(strings.TrimSpace(s))) {
	case "", Both:
		return Both, nil
	case Up:
		return Up, nil
	case Down:
		return Down, nil
	}
	return "", fmt.Errorf("invalid direction %q (want both, up or down)", s)
}

// allows reports whether a deviation with the given sign (+1/-1) may vote.
func (d Direction) allows(sign float64) bool {
	switch d {
	case Up:
		return sign > 0
	case Down:
		return sign < 0
	default:
		return sign != 0
	}
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }
