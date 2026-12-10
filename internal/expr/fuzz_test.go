package expr

import (
	"errors"
	"math"
	"testing"
)

// FuzzParse checks that no input can make the parser panic, that every
// error is a *SyntaxError, and that accepted formulas survive a
// String -> Parse round trip with identical results.
//
//	go test -fuzz=FuzzParse -fuzztime=30s ./internal/expr
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		"100 * sum(orders) / sum(sessions)", "sum(revenue)/sum(orders)", "--3", "-(1+2)*sum(a)",
		"safe_div(sum(a), count())", "min(x) + max(y)", "1e21", "1..2", "sum()", ")", "", "((((", "2 *",
		"avg(x) / 0", "SUM(x) - -1e-7", "count() * 0",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		e, err := Parse(src)
		if err != nil {
			var se *SyntaxError
			if !errors.As(err, &se) {
				t.Fatalf("Parse(%q) returned %T, want *SyntaxError", src, err)
			}
			return
		}
		canon := e.String()
		again, err := Parse(canon)
		if err != nil {
			t.Fatalf("canonical form %q of %q does not parse: %v", canon, src, err)
		}
		if again.String() != canon {
			t.Fatalf("round trip not stable: %q -> %q -> %q", src, canon, again.String())
		}
		a, b := e.Eval(shop), again.Eval(shop)
		if !(a == b || (math.IsNaN(a) && math.IsNaN(b))) {
			t.Fatalf("Eval differs after round trip for %q: %v vs %v", src, a, b)
		}
	})
}
