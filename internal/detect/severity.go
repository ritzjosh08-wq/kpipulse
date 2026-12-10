package detect

import "math"

// Severity levels, from least to most urgent.
const (
	// SeverityMinor is a real but small deviation.
	SeverityMinor = "minor"
	// SeverityMajor needs attention soon.
	SeverityMajor = "major"
	// SeverityCritical needs attention now.
	SeverityCritical = "critical"
)

// Severity grades an anomaly.
//
// Statistical size: the smaller of |score| and |robust|, so both the
// parametric and the robust detector must agree it is large (>= 10
// critical, >= 6 major). Business size: impact is the relative deviation of
// the impact measure (0.25 = 25% of expected revenue); >= 0.2 makes it at
// least major and >= 0.5 critical, so a modest z-score on a big money loss
// is not filed as minor. NaN inputs are ignored.
func Severity(score, robust, impact float64) string {
	a, b := math.Abs(score), math.Abs(robust)
	m := math.Min(a, b)
	switch {
	case math.IsNaN(a):
		m = b
	case math.IsNaN(b):
		m = a
	}
	level := SeverityMinor
	switch {
	case m >= 10:
		level = SeverityCritical
	case m >= 6:
		level = SeverityMajor
	}
	imp := math.Abs(impact)
	switch {
	case imp >= 0.5:
		level = SeverityCritical
	case imp >= 0.2 && SeverityRank(level) < SeverityRank(SeverityMajor):
		level = SeverityMajor
	}
	return level
}

// SeverityRank orders severities: minor=1, major=2, critical=3, unknown=0.
func SeverityRank(s string) int {
	switch s {
	case SeverityMinor:
		return 1
	case SeverityMajor:
		return 2
	case SeverityCritical:
		return 3
	}
	return 0
}

// Accuracy is a confusion matrix for scoring detections against labels.
type Accuracy struct {
	TP, FP, FN, TN int
}

// Add records one prediction against its ground-truth label.
func (a *Accuracy) Add(predicted, actual bool) {
	switch {
	case predicted && actual:
		a.TP++
	case predicted:
		a.FP++
	case actual:
		a.FN++
	default:
		a.TN++
	}
}

// Precision is TP / (TP + FP): of the alerts raised, how many were real.
// NaN when nothing was predicted.
func (a Accuracy) Precision() float64 { return ratio(a.TP, a.TP+a.FP) }

// Recall is TP / (TP + FN): of the real anomalies, how many were caught.
// NaN when there were no real anomalies.
func (a Accuracy) Recall() float64 { return ratio(a.TP, a.TP+a.FN) }

// F1 is the harmonic mean of precision and recall.
func (a Accuracy) F1() float64 {
	p, r := a.Precision(), a.Recall()
	if p+r == 0 {
		return 0
	}
	return 2 * p * r / (p + r)
}

func ratio(n, d int) float64 {
	if d == 0 {
		return math.NaN()
	}
	return float64(n) / float64(d)
}
