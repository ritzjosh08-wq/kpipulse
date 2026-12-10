package expr

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

var shop = MapEnv{
	Sums: map[string]float64{"sessions": 1000, "orders": 30, "revenue": 2400, "zero": 0},
	N:    4,
}

func TestEval(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want float64
	}{
		{"conversion rate", "sum(orders) / sum(sessions)", 0.03},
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
		{"decimal literal", "sum(orders) * 0.5", 15},
		{"percent", "100 * sum(orders) / sum(sessions)", 3},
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
	for _, src := range []string{"sum(orders) / sum(zero)", "1/0", "avg(revenue)"} {
		env := shop
		if src == "avg(revenue)" {
			env = MapEnv{Sums: map[string]float64{"revenue": 5}, N: 0}
		}
		if got := MustParse(src).Eval(env); !math.IsNaN(got) {
			t.Errorf("Eval(%q) = %v, want NaN", src, got)
		}
	}
}

func TestMeasuresSortedUnique(t *testing.T) {
	e := MustParse("sum(revenue) / sum(orders) + avg(orders) - count() + sum(aov)")
	want := []string{"aov", "orders", "revenue"}
	if got := e.Measures(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Measures() = %v, want %v", got, want)
	}
	if got := MustParse("count() * 2").Measures(); len(got) != 0 {
		t.Fatalf("Measures() of count-only formula = %v, want empty", got)
	}
}

func TestSourceAndString(t *testing.T) {
	e := MustParse("1 + 2 * sum(x)")
	if e.Source() != "1 + 2 * sum(x)" {
		t.Errorf("Source() = %q", e.Source())
	}
	if want := "(1 + (2 * sum(x)))"; e.String() != want {
		t.Errorf("String() = %q, want %q", e.String(), want)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		src     string
		wantErr string
	}{
		{"", "empty formula"},
		{"sum(orders))", `unexpected ")" at position 12`},
		{"(1 + 2))", `unexpected ")" at position 8`},
		{"1 + )", `unexpected ")" at position 5`},
		{"sum()", `expected a measure name but found ")" at position 5`},
		{"1..2", `invalid number "1..2" at position 1`},
		{"median(x)", `unknown function "median" at position 1`},
		{"sum(x) sum(y)", `unexpected "sum" at position 8`},
		{"count(x)", `expected ")" but found "x" at position 7`},
		{"(1 + 2", `expected ")" but found end of input at position 7`},
		{"orders", `bare measure "orders" at position 1 (did you mean sum(orders)?)`},
		{"sum orders", `expected "(" after sum but found "orders" at position 5`},
		{"1 + $", `unexpected character '$' at position 5`},
		{"2 *", "unexpected end of input at position 4"},
	}
	for _, tt := range tests {
		t.Run(tt.src, func(t *testing.T) {
			_, err := Parse(tt.src)
			if err == nil {
				t.Fatalf("Parse(%q) succeeded, want error containing %q", tt.src, tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Parse(%q) error = %q, want it to contain %q", tt.src, err, tt.wantErr)
			}
		})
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

func BenchmarkEval(b *testing.B) {
	e := MustParse("sum(revenue) / sum(orders) * 100 - avg(revenue)")
	for i := 0; i < b.N; i++ {
		_ = e.Eval(shop)
	}
}
