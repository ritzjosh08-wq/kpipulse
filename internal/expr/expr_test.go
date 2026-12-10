package expr

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
)

var shop = MapEnv{
	Sums: map[string]float64{"sessions": 1000, "orders": 30, "revenue": 2400, "zero": 0},
	Mins: map[string]float64{"latency": 12},
	Maxs: map[string]float64{"latency": 950},
	N:    4,
}

// sumsOnly is an Env without Extremes support.
type sumsOnly struct{}

func (sumsOnly) Sum(string) float64 { return 1 }
func (sumsOnly) Count() float64     { return 1 }

func TestEval(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want float64
	}{
		{"conversion rate", "sum(orders) / sum(sessions)", 0.03},
		{"conversion percent", "100 * sum(orders) / sum(sessions)", 3},
		{"average order value", "sum(revenue)/sum(orders)", 80},
		{"precedence", "1 + 2 * 3", 7},
		{"parentheses", "(1 + 2) * 3", 9},
		{"left associative minus", "10 - 4 - 3", 3},
		{"left associative divide", "100 / 10 / 2", 5},
		{"unary minus", "-sum(orders) + 50", 20},
		{"double unary minus", "--3", 3},
		{"case insensitive", "SUM(orders) / Sum(sessions)", 0.03},
		{"count", "count()", 4},
		{"avg", "avg(revenue)", 600},
		{"min", "min(latency)", 12},
		{"max", "MAX(latency)", 950},
		{"safe_div normal", "safe_div(sum(orders), sum(sessions))", 0.03},
		{"safe_div by zero is 0", "safe_div(sum(orders), sum(zero))", 0},
		{"decimal and exponent", "sum(orders) * 0.5 + 1e2 - 2.5E+1", 90},
		{"missing measure is zero", "sum(nope)", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, err := Parse(tt.src)
			if err != nil {
				t.Fatalf("Parse(%q): %v", tt.src, err)
			}
			if got := e.Eval(shop); math.Abs(got-tt.want) > 1e-9 {
				t.Fatalf("Eval(%q) = %v, want %v", tt.src, got, tt.want)
			}
		})
	}
}

func TestDivideByZeroIsNaN(t *testing.T) {
	tests := []struct {
		src string
		env Env
	}{
		{"sum(orders) / sum(zero)", shop},
		{"1 / 0", shop},
		{"avg(revenue)", MapEnv{Sums: map[string]float64{"revenue": 5}}},
		{"min(latency)", sumsOnly{}},
		{"max(unknown)", shop},
	}
	for _, tt := range tests {
		if got := MustParse(tt.src).Eval(tt.env); !math.IsNaN(got) {
			t.Errorf("Eval(%q) = %v, want NaN", tt.src, got)
		}
	}
}

func TestConstantFolding(t *testing.T) {
	tests := []struct{ src, want string }{
		{"100 * sum(x) / 2", "50 * sum(x)"},
		{"sum(x) * 2 * 3", "6 * sum(x)"},
		{"2 * (3 * sum(x))", "6 * sum(x)"},
		{"1 + 2 * 3", "7"},
		{"-(-sum(x))", "sum(x)"},
		{"-(2)", "-2"},
		{"sum(x) * 1", "sum(x)"},
		{"sum(x) / 1", "sum(x)"},
		{"sum(x) + 0", "sum(x)"},
		{"0 - sum(x)", "-sum(x)"},
		{"sum(a) - (sum(b) - sum(c))", "sum(a) - (sum(b) - sum(c))"},
		{"(sum(a) - sum(b)) - sum(c)", "sum(a) - sum(b) - sum(c)"},
		{"-(sum(a) + 1)", "-(sum(a) + 1)"},
		{"sum(a) - -3", "sum(a) - -3"},
		{"1 / 0", "1 / 0"}, // not folded: the result is not a finite number
		{"Safe_Div(sum(a) , COUNT())", "safe_div(sum(a), count())"},
	}
	for _, tt := range tests {
		if got := MustParse(tt.src).String(); got != tt.want {
			t.Errorf("String(%q) = %q, want %q", tt.src, got, tt.want)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	for _, src := range []string{
		"100 * sum(orders) / sum(sessions)", "sum(revenue)/sum(orders)", "-(1 + 2) * sum(a) - -sum(b)",
		"safe_div(sum(a) - 1, count()) / max(x)", "1e21 * sum(a) + 1e-7", "((((sum(a)))))",
	} {
		e := MustParse(src)
		again, err := Parse(e.String())
		if err != nil {
			t.Fatalf("re-parse of %q (%q): %v", src, e.String(), err)
		}
		if again.String() != e.String() {
			t.Fatalf("round trip %q -> %q -> %q", src, e.String(), again.String())
		}
	}
}

func TestMeasuresAndSource(t *testing.T) {
	e := MustParse("sum(revenue) / sum(orders) + avg(orders) - count() + max(aov)")
	if want := []string{"aov", "orders", "revenue"}; !reflect.DeepEqual(e.Measures(), want) {
		t.Fatalf("Measures() = %v, want %v", e.Measures(), want)
	}
	if !e.UsesExtremes() || MustParse("sum(a)").UsesExtremes() {
		t.Fatal("UsesExtremes wrong")
	}
	if got := MustParse("count() * 2").Measures(); len(got) != 0 {
		t.Fatalf("Measures() of count-only formula = %v", got)
	}
	if MustParse(" 1 +  2 ").Source() != " 1 +  2 " {
		t.Fatal("Source() must return the original text")
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		src     string
		wantErr string
		pos     int
	}{
		{"", "empty formula", 1},
		{"   ", "empty formula", 1},
		{"sum(a) + )", `unexpected ")"`, 10},
		{"sum(orders))", `unexpected ")"`, 12},
		{"sum()", `expected a measure name but found ")"`, 5},
		{"1..2", `invalid number "1..2"`, 1},
		{".", `invalid number "."`, 1},
		{"1e999", `invalid number "1e999"`, 1},
		{"median(x)", `unknown function "median"`, 1},
		{"sum(x) sum(y)", `unexpected "sum"`, 8},
		{"count(x)", `expected ")" but found "x"`, 7},
		{"(1 + 2", `expected ")" but found end of input`, 7},
		{"orders", `bare measure "orders"`, 1},
		{"sum orders", `expected "(" after sum but found "orders"`, 5},
		{"safe_div(1)", `expected "," but found ")"`, 11},
		{"1 + $", `unexpected character '$'`, 5},
		{"2 *", "unexpected end of input", 4},
		{strings.Repeat("(", MaxDepth+1) + "1" + strings.Repeat(")", MaxDepth+1), "nested deeper", MaxDepth + 1},
		{strings.Repeat("1", MaxSourceLen+1), "longer than", 1},
	}
	for _, tt := range tests {
		name := tt.src
		if len(name) > 20 {
			name = name[:20]
		}
		t.Run(name, func(t *testing.T) {
			_, err := Parse(tt.src)
			var se *SyntaxError
			if !errors.As(err, &se) {
				t.Fatalf("Parse(%q) error = %v, want *SyntaxError", tt.src, err)
			}
			if !strings.Contains(se.Msg, tt.wantErr) || se.Pos != tt.pos {
				t.Fatalf("Parse(%q) = %q at %d, want %q at %d", tt.src, se.Msg, se.Pos, tt.wantErr, tt.pos)
			}
		})
	}
}

func TestErrorCaretSnippet(t *testing.T) {
	_, err := Parse("sum(a) + )")
	want := "unexpected \")\" at position 10\nsum(a) + )\n         ^"
	if err == nil || err.Error() != want {
		t.Fatalf("error =\n%v\nwant\n%s", err, want)
	}
}

func TestMustParsePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("MustParse did not panic on invalid input")
		}
	}()
	MustParse("sum(")
}

func BenchmarkParse(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = Parse("100 * sum(orders) / sum(sessions)")
	}
}

func BenchmarkEval(b *testing.B) {
	e := MustParse("sum(revenue) / sum(orders) * 100 - avg(revenue)")
	var env Env = shop
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = e.Eval(env)
	}
}
