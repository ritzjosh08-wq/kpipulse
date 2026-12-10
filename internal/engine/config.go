package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/expr"
)

// Duration is a time.Duration that reads JSON as either a Go duration
// string ("1m", "30s") or a number of seconds (60).
type Duration time.Duration

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// MarshalJSON writes the duration as a string such as "1m0s".
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON accepts "1m" or 60.
func (d *Duration) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	secs, err := strconv.ParseFloat(string(b), 64)
	if err != nil {
		return fmt.Errorf("invalid duration %s: want a string like \"1m\" or seconds", b)
	}
	*d = Duration(secs * float64(time.Second))
	return nil
}

// KPI display formats.
const (
	// FormatNumber renders a plain number.
	FormatNumber = "number"
	// FormatPercent renders a percentage (the value is already ×100).
	FormatPercent = "percent"
	// FormatCurrency renders money.
	FormatCurrency = "currency"
)

// KPIConfig defines one KPI to monitor.
type KPIConfig struct {
	Name          string   `json:"name"`
	Expr          string   `json:"expr"`
	Description   string   `json:"description,omitempty"`
	Unit          string   `json:"unit,omitempty"`
	Format        string   `json:"format,omitempty"`         // number | percent | currency
	Owner         string   `json:"owner,omitempty"`          // team or person paged for it
	Tags          []string `json:"tags,omitempty"`           // used by alert routing rules
	Direction     string   `json:"direction,omitempty"`      // both | up | down
	ImpactMeasure string   `json:"impact_measure,omitempty"` // e.g. revenue
}

// HasTag reports whether the KPI carries tag.
func (k KPIConfig) HasTag(tag string) bool {
	for _, t := range k.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// Config is the full engine configuration, normally loaded from JSON.
type Config struct {
	Bucket             Duration      `json:"bucket"`
	AllowedLateness    Duration      `json:"allowed_lateness"`
	History            int           `json:"history"`
	MaxCardinality     int           `json:"max_cardinality"`
	IncidentGap        int           `json:"incident_gap"`
	MinIncidentBuckets int           `json:"min_incident_buckets"`
	Workers            int           `json:"workers,omitempty"` // analysis goroutines; 0 = GOMAXPROCS
	Detector           detect.Config `json:"detector"`
	KPIs               []KPIConfig   `json:"kpis"`
}

// KPI is a validated KPI with its compiled formula.
type KPI struct {
	KPIConfig
	Formula *expr.Expr
	Dir     detect.Direction
}

// DefaultConfig returns a ready-to-use e-commerce configuration with 24
// hours of history.
func DefaultConfig() Config {
	c := Config{
		Bucket:          Duration(time.Minute),
		AllowedLateness: Duration(10 * time.Second),
		History:         1440,
		KPIs: []KPIConfig{
			{Name: "sessions", Expr: "sum(sessions)", Description: "Visits to the store", Format: FormatNumber,
				Owner: "growth", Tags: []string{"traffic"}, Direction: "both"},
			{Name: "orders", Expr: "sum(orders)", Description: "Completed orders", Format: FormatNumber,
				Owner: "checkout", Tags: []string{"revenue"}, Direction: "down", ImpactMeasure: "revenue"},
			{Name: "revenue", Expr: "sum(revenue)", Description: "Gross revenue", Unit: "$", Format: FormatCurrency,
				Owner: "checkout", Tags: []string{"revenue"}, Direction: "down", ImpactMeasure: "revenue"},
			{Name: "conversion_rate", Expr: "100 * sum(orders) / sum(sessions)", Description: "Orders per session",
				Unit: "%", Format: FormatPercent, Owner: "checkout", Tags: []string{"revenue", "funnel"},
				Direction: "down", ImpactMeasure: "revenue"},
			{Name: "avg_order_value", Expr: "sum(revenue) / sum(orders)", Description: "Revenue per order",
				Unit: "$", Format: FormatCurrency, Owner: "merchandising", Direction: "both"},
			{Name: "checkout_latency_ms", Expr: "sum(checkout_ms) / sum(orders)", Description: "Mean checkout latency",
				Unit: "ms", Format: FormatNumber, Owner: "platform", Tags: []string{"performance"}, Direction: "up"},
		},
	}
	// The default config is a constant covered by tests; Validate only
	// fills defaults here.
	_ = c.Validate()
	return c
}

// LoadConfig reads and validates a JSON config file. Unknown fields are
// rejected so typos surface immediately.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Validate fills defaults and checks that KPI names are unique, formulas
// parse and directions are valid. All problems are reported together.
func (c *Config) Validate() error {
	if c.Bucket <= 0 {
		c.Bucket = Duration(time.Minute)
	}
	if c.AllowedLateness < 0 {
		c.AllowedLateness = 0
	}
	if c.History <= 0 {
		c.History = 240
	}
	if c.MaxCardinality <= 0 {
		c.MaxCardinality = 200
	}
	if c.IncidentGap <= 0 {
		c.IncidentGap = 3
	}
	if c.MinIncidentBuckets <= 0 {
		c.MinIncidentBuckets = 3
	}
	if c.Workers <= 0 {
		c.Workers = runtime.GOMAXPROCS(0)
	}
	c.Detector = c.Detector.WithDefaults()

	var errs []error
	if err := c.Detector.Validate(); err != nil {
		errs = append(errs, err)
	}
	if len(c.KPIs) == 0 {
		errs = append(errs, errors.New("no kpis configured"))
	}
	seen := map[string]bool{}
	for i := range c.KPIs {
		k := &c.KPIs[i]
		k.Name = strings.TrimSpace(k.Name)
		if k.Name == "" {
			errs = append(errs, fmt.Errorf("kpi #%d has no name", i+1))
			continue
		}
		if seen[k.Name] {
			errs = append(errs, fmt.Errorf("duplicate kpi name %q", k.Name))
		}
		seen[k.Name] = true
		if _, err := expr.Parse(k.Expr); err != nil {
			errs = append(errs, fmt.Errorf("kpi %q: %w", k.Name, err))
		}
		dir, err := detect.ParseDirection(k.Direction)
		if err != nil {
			errs = append(errs, fmt.Errorf("kpi %q: %w", k.Name, err))
		}
		k.Direction = string(dir)
		switch k.Format {
		case "":
			k.Format = FormatNumber
		case FormatNumber, FormatPercent, FormatCurrency:
		default:
			errs = append(errs, fmt.Errorf("kpi %q: invalid format %q (want number, percent or currency)", k.Name, k.Format))
		}
		if k.ImpactMeasure != "" && strings.TrimSpace(k.ImpactMeasure) != k.ImpactMeasure {
			errs = append(errs, fmt.Errorf("kpi %q: impact_measure has surrounding spaces", k.Name))
		}
	}
	return errors.Join(errs...)
}

// CompileKPIs returns the KPIs with parsed formulas. Call Validate first.
func (c Config) CompileKPIs() ([]KPI, error) {
	out := make([]KPI, 0, len(c.KPIs))
	for _, k := range c.KPIs {
		f, err := expr.Parse(k.Expr)
		if err != nil {
			return nil, fmt.Errorf("kpi %q: %w", k.Name, err)
		}
		dir, err := detect.ParseDirection(k.Direction)
		if err != nil {
			return nil, fmt.Errorf("kpi %q: %w", k.Name, err)
		}
		out = append(out, KPI{KPIConfig: k, Formula: f, Dir: dir})
	}
	return out, nil
}
