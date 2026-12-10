// Package expr implements the KPI formula language used by KPI Pulse.
//
// A KPI is arithmetic over aggregated measures, for example
//
//	100 * sum(orders) / sum(sessions)      conversion rate in percent
//	sum(revenue) / sum(orders)             average order value
//	safe_div(sum(errors), count())         errors per row, 0 when empty
//	max(latency_ms)                        worst latency in the bucket
//
// Grammar (recursive descent, one function per rule):
//
//	expr   = term   { ("+" | "-") term } ;
//	term   = factor { ("*" | "/") factor } ;
//	factor = number | call | "(" expr ")" | "-" factor ;
//	call   = ("sum"|"avg"|"min"|"max") "(" ident ")"
//	       | "count" "(" ")"
//	       | "safe_div" "(" expr "," expr ")" ;
//
// Constants are folded at parse time, so 100 * sum(x) / 2 is stored and
// printed as 50 * sum(x). Division by zero never panics: "/" yields NaN,
// which the rest of the system treats as "no data"; safe_div yields 0.
package expr

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

// Limits that keep hostile input (very long or deeply nested formulas)
// from exhausting memory or the stack.
const (
	MaxSourceLen = 4096
	MaxDepth     = 128
)

// Env supplies aggregated values to a formula during evaluation.
type Env interface {
	// Sum returns the total of a measure over the rows being evaluated.
	Sum(measure string) float64
	// Count returns the number of rows being evaluated.
	Count() float64
}

// Extremes is optionally implemented by an Env that tracks per-measure
// minimum and maximum values. min() and max() evaluate to NaN on an Env
// that does not implement it.
type Extremes interface {
	Min(measure string) float64
	Max(measure string) float64
}

// MapEnv is a simple Env backed by maps, handy for tests and examples.
type MapEnv struct {
	Sums map[string]float64
	Mins map[string]float64
	Maxs map[string]float64
	N    float64
}

// Sum implements Env.
func (m MapEnv) Sum(measure string) float64 { return m.Sums[measure] }

// Count implements Env.
func (m MapEnv) Count() float64 { return m.N }

// Min implements Extremes; NaN when unknown.
func (m MapEnv) Min(measure string) float64 { return lookup(m.Mins, measure) }

// Max implements Extremes; NaN when unknown.
func (m MapEnv) Max(measure string) float64 { return lookup(m.Maxs, measure) }

func lookup(m map[string]float64, k string) float64 {
	if v, ok := m[k]; ok {
		return v
	}
	return math.NaN()
}

// Expr is a parsed, immutable KPI formula. It is safe for concurrent use.
type Expr struct {
	src      string
	root     node
	measures []string
}

// Parse compiles a formula, folding constant sub-expressions. A failure is
// returned as a *SyntaxError carrying the position of the problem.
func Parse(src string) (*Expr, error) {
	if len([]rune(src)) > MaxSourceLen {
		return nil, synErr("", 1, "formula longer than %d characters", MaxSourceLen)
	}
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{src: src, toks: toks}
	if p.peek().kind == tokEOF {
		return nil, synErr(src, 1, "empty formula")
	}
	root, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tokEOF {
		return nil, synErr(src, t.pos, "unexpected %s", t.describe())
	}
	set := map[string]struct{}{}
	collectMeasures(root, set)
	ms := make([]string, 0, len(set))
	for m := range set {
		ms = append(ms, m)
	}
	sort.Strings(ms)
	return &Expr{src: src, root: root, measures: ms}, nil
}

// MustParse is like Parse but panics on error. Use it only for constants.
func MustParse(src string) *Expr {
	e, err := Parse(src)
	if err != nil {
		panic("expr: " + err.Error())
	}
	return e
}

// Eval evaluates the formula against env. The result is NaN when a "/"
// divides by zero or min/max is unavailable.
func (e *Expr) Eval(env Env) float64 { return e.root.eval(env) }

// Measures returns the sorted, de-duplicated measure names the formula
// uses. The returned slice must not be modified.
func (e *Expr) Measures() []string { return e.measures }

// UsesExtremes reports whether the formula calls min() or max(). Such
// formulas cannot be evaluated on counterfactual (subtracted) aggregates.
func (e *Expr) UsesExtremes() bool { return usesExtremes(e.root) }

// Source returns the formula exactly as it was written.
func (e *Expr) Source() string { return e.src }

// String returns the canonical form: folded constants, lower-case function
// names, single spaces around operators and only the parentheses the tree
// needs. Parse(e.String()).String() == e.String() always holds.
func (e *Expr) String() string { return e.root.String() }

// ------------------------------------------------------------------- AST

// node is one element of the abstract syntax tree.
type node interface {
	eval(env Env) float64
	String() string
	prec() int // binding strength, for minimal parenthesisation
}

const (
	precAdd = iota + 1
	precMul
	precUnary
	precAtom
)

// numNode is a numeric literal.
type numNode struct{ v float64 }

func (n numNode) eval(Env) float64 { return n.v }
func (n numNode) String() string   { return strconv.FormatFloat(n.v, 'g', -1, 64) }
func (n numNode) prec() int {
	if n.v < 0 || (n.v == 0 && math.Signbit(n.v)) {
		return precUnary // prints with a leading "-"
	}
	return precAtom
}

// aggNode is sum/avg/min/max of a measure.
type aggNode struct {
	fn      string
	measure string
}

func (n aggNode) eval(env Env) float64 {
	switch n.fn {
	case "sum":
		return env.Sum(n.measure)
	case "avg":
		return div(env.Sum(n.measure), env.Count())
	}
	x, ok := env.(Extremes)
	if !ok {
		return math.NaN()
	}
	if n.fn == "min" {
		return x.Min(n.measure)
	}
	return x.Max(n.measure)
}
func (n aggNode) String() string { return n.fn + "(" + n.measure + ")" }
func (aggNode) prec() int        { return precAtom }

// countNode is count().
type countNode struct{}

func (countNode) eval(env Env) float64 { return env.Count() }
func (countNode) String() string       { return "count()" }
func (countNode) prec() int            { return precAtom }

// safeDivNode is safe_div(a, b): a/b, or 0 when b is 0.
type safeDivNode struct{ a, b node }

func (n safeDivNode) eval(env Env) float64 {
	b := n.b.eval(env)
	if b == 0 {
		return 0
	}
	return n.a.eval(env) / b
}
func (n safeDivNode) String() string { return "safe_div(" + n.a.String() + ", " + n.b.String() + ")" }
func (safeDivNode) prec() int        { return precAtom }

// negNode is unary minus.
type negNode struct{ x node }

func (n negNode) eval(env Env) float64 { return -n.x.eval(env) }
func (n negNode) String() string       { return "-" + paren(n.x, n.x.prec() < precAtom) }
func (negNode) prec() int              { return precUnary }

// binNode is a binary operation.
type binNode struct {
	op   byte
	l, r node
}

func (n binNode) eval(env Env) float64 {
	l, r := n.l.eval(env), n.r.eval(env)
	switch n.op {
	case '+':
		return l + r
	case '-':
		return l - r
	case '*':
		return l * r
	default:
		return div(l, r)
	}
}

func (n binNode) prec() int {
	if n.op == '+' || n.op == '-' {
		return precAdd
	}
	return precMul
}

// String keeps the tree shape with minimal parentheses: the left operand
// needs them if it binds more loosely, the right operand also if it binds
// equally (operators are left-associative).
func (n binNode) String() string {
	p := n.prec()
	return paren(n.l, n.l.prec() < p) + " " + string(n.op) + " " + paren(n.r, n.r.prec() <= p)
}

func paren(n node, wrap bool) string {
	if wrap {
		return "(" + n.String() + ")"
	}
	return n.String()
}

// div divides and returns NaN instead of ±Inf when the denominator is zero.
func div(a, b float64) float64 {
	if b == 0 {
		return math.NaN()
	}
	return a / b
}

func collectMeasures(n node, set map[string]struct{}) {
	switch n := n.(type) {
	case aggNode:
		set[n.measure] = struct{}{}
	case negNode:
		collectMeasures(n.x, set)
	case binNode:
		collectMeasures(n.l, set)
		collectMeasures(n.r, set)
	case safeDivNode:
		collectMeasures(n.a, set)
		collectMeasures(n.b, set)
	}
}

func usesExtremes(n node) bool {
	switch n := n.(type) {
	case aggNode:
		return n.fn == "min" || n.fn == "max"
	case negNode:
		return usesExtremes(n.x)
	case binNode:
		return usesExtremes(n.l) || usesExtremes(n.r)
	case safeDivNode:
		return usesExtremes(n.a) || usesExtremes(n.b)
	}
	return false
}

// ---------------------------------------------------------- constant folding

// foldConst evaluates a constant operation; ok is false when the result
// would not be a finite number (e.g. 1/0), so it is left unfolded.
func foldConst(op byte, a, b float64) (float64, bool) {
	var v float64
	switch op {
	case '+':
		v = a + b
	case '-':
		v = a - b
	case '*':
		v = a * b
	default:
		if b == 0 {
			return 0, false
		}
		v = a / b
	}
	return v, !math.IsNaN(v) && !math.IsInf(v, 0)
}

// mkNeg builds -x, folding constants and double negation.
func mkNeg(x node) node {
	switch x := x.(type) {
	case numNode:
		return numNode{v: -x.v}
	case negNode:
		return x.x
	}
	return negNode{x: x}
}

// mkBin builds l op r with constant folding. Only rewrites that are exact
// for every input (including NaN) are applied; reassociating constants
// (c1*X)*c2 = (c1*c2)*X may differ in the last floating-point bit.
func mkBin(op byte, l, r node) node {
	lc, lok := l.(numNode)
	rc, rok := r.(numNode)
	if lok && rok {
		if v, ok := foldConst(op, lc.v, rc.v); ok {
			return numNode{v: v}
		}
		return binNode{op: op, l: l, r: r}
	}
	switch op {
	case '*':
		if rok { // canonical order: constant first
			l, r, lc, lok = r, l, rc, true
		}
		if lok {
			if lc.v == 1 {
				return r
			}
			if in, ok := r.(binNode); ok && in.op == '*' {
				if c2, ok := in.l.(numNode); ok {
					if v, ok := foldConst('*', lc.v, c2.v); ok {
						return mkBin('*', numNode{v: v}, in.r)
					}
				}
			}
		}
	case '/':
		if rok && rc.v == 1 {
			return l
		}
		if rok && rc.v != 0 {
			if in, ok := l.(binNode); ok && in.op == '*' {
				if c1, ok := in.l.(numNode); ok {
					if v, ok := foldConst('/', c1.v, rc.v); ok {
						return mkBin('*', numNode{v: v}, in.r)
					}
				}
			}
		}
	case '+', '-':
		if rok && rc.v == 0 {
			return l
		}
		if lok && lc.v == 0 {
			if op == '+' {
				return r
			}
			return mkNeg(r)
		}
	}
	return binNode{op: op, l: l, r: r}
}

// ---------------------------------------------------------------- parser

// parser is a recursive-descent parser over a token slice.
type parser struct {
	src   string
	toks  []token
	i     int
	depth int
}

func (p *parser) peek() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tokEOF {
		p.i++
	}
	return t
}

func (p *parser) expect(k tokenKind, what string) (token, error) {
	t := p.next()
	if t.kind != k {
		return t, synErr(p.src, t.pos, "expected %s but found %s", what, t.describe())
	}
	return t, nil
}

// enter guards recursion depth so nested input cannot overflow the stack.
func (p *parser) enter(t token) error {
	p.depth++
	if p.depth > MaxDepth {
		return synErr(p.src, t.pos, "formula nested deeper than %d levels", MaxDepth)
	}
	return nil
}

// parseExpr: term { ("+"|"-") term }
func (p *parser) parseExpr() (node, error) {
	left, err := p.parseTerm()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.kind != tokPlus && t.kind != tokMinus {
			return left, nil
		}
		p.next()
		right, err := p.parseTerm()
		if err != nil {
			return nil, err
		}
		left = mkBin(t.text[0], left, right)
	}
}

// parseTerm: factor { ("*"|"/") factor }
func (p *parser) parseTerm() (node, error) {
	left, err := p.parseFactor()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		if t.kind != tokStar && t.kind != tokSlash {
			return left, nil
		}
		p.next()
		right, err := p.parseFactor()
		if err != nil {
			return nil, err
		}
		left = mkBin(t.text[0], left, right)
	}
}

// parseFactor: number | call | "(" expr ")" | "-" factor
func (p *parser) parseFactor() (node, error) {
	t := p.next()
	if err := p.enter(t); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	switch t.kind {
	case tokNumber:
		return numNode{v: t.num}, nil
	case tokMinus:
		x, err := p.parseFactor()
		if err != nil {
			return nil, err
		}
		return mkNeg(x), nil
	case tokLParen:
		x, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(tokRParen, `")"`); err != nil {
			return nil, err
		}
		return x, nil
	case tokIdent:
		return p.parseCall(t)
	default:
		return nil, synErr(p.src, t.pos, "unexpected %s", t.describe())
	}
}

// parseCall: ("sum"|"avg"|"min"|"max") "(" ident ")" | "count" "(" ")"
// | "safe_div" "(" expr "," expr ")"
func (p *parser) parseCall(name token) (node, error) {
	fn := strings.ToLower(name.text)
	switch fn {
	case "sum", "avg", "min", "max", "count", "safe_div":
	default:
		if p.peek().kind != tokLParen {
			return nil, synErr(p.src, name.pos, "bare measure %q (did you mean sum(%s)?)", name.text, name.text)
		}
		return nil, synErr(p.src, name.pos, "unknown function %q (want sum, avg, min, max, count or safe_div)", name.text)
	}
	if _, err := p.expect(tokLParen, `"(" after `+fn); err != nil {
		return nil, err
	}
	switch fn {
	case "count":
		if _, err := p.expect(tokRParen, `")"`); err != nil {
			return nil, err
		}
		return countNode{}, nil
	case "safe_div":
		a, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(tokComma, `","`); err != nil {
			return nil, err
		}
		b, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(tokRParen, `")"`); err != nil {
			return nil, err
		}
		return safeDivNode{a: a, b: b}, nil
	}
	arg, err := p.expect(tokIdent, "a measure name")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(tokRParen, `")"`); err != nil {
		return nil, err
	}
	return aggNode{fn: fn, measure: arg.text}, nil
}
