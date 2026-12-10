// Package expr implements the tiny KPI formula language used by KPI Pulse.
//
// A KPI is defined as arithmetic over aggregated measures, for example
//
//	sum(orders) / sum(sessions)        conversion rate
//	sum(revenue) / sum(orders)         average order value
//	avg(latency_ms)                    mean latency
//	count()                            number of rows
//
// Grammar (recursive descent, one function per rule):
//
//	expr   = term   { ("+" | "-") term } ;
//	term   = factor { ("*" | "/") factor } ;
//	factor = number | call | "(" expr ")" | "-" factor ;
//	call   = ("sum" | "avg") "(" ident ")" | "count" "(" ")" ;
//
// Division by zero never panics: it yields NaN, which the rest of the system
// treats as "no data".
package expr

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Env supplies aggregated values to a formula during evaluation.
type Env interface {
	// Sum returns the total of a measure over the rows being evaluated.
	Sum(measure string) float64
	// Count returns the number of rows being evaluated.
	Count() float64
}

// MapEnv is a simple Env backed by a map, handy for tests and examples.
type MapEnv struct {
	Sums map[string]float64
	N    float64
}

// Sum implements Env.
func (m MapEnv) Sum(measure string) float64 { return m.Sums[measure] }

// Count implements Env.
func (m MapEnv) Count() float64 { return m.N }

// node is one element of the abstract syntax tree.
type node interface {
	eval(env Env) float64
	String() string
}

// numNode is a numeric literal. Each node type below implements eval and
// String; String renders the canonical, fully parenthesised form.
type numNode struct{ v float64 }

func (n numNode) eval(Env) float64 { return n.v }
func (n numNode) String() string   { return strconv.FormatFloat(n.v, 'g', -1, 64) }

type sumNode struct{ measure string }

func (n sumNode) eval(env Env) float64 { return env.Sum(n.measure) }
func (n sumNode) String() string       { return "sum(" + n.measure + ")" }

type avgNode struct{ measure string }

func (n avgNode) eval(env Env) float64 { return div(env.Sum(n.measure), env.Count()) }
func (n avgNode) String() string       { return "avg(" + n.measure + ")" }

type countNode struct{}

func (countNode) eval(env Env) float64 { return env.Count() }
func (countNode) String() string       { return "count()" }

type negNode struct{ x node }

func (n negNode) eval(env Env) float64 { return -n.x.eval(env) }
func (n negNode) String() string       { return "(-" + n.x.String() + ")" }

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

func (n binNode) String() string {
	return "(" + n.l.String() + " " + string(n.op) + " " + n.r.String() + ")"
}

// div divides and returns NaN instead of ±Inf when the denominator is zero.
func div(a, b float64) float64 {
	if b == 0 {
		return math.NaN()
	}
	return a / b
}

// Expr is a parsed, immutable KPI formula. It is safe for concurrent use.
type Expr struct {
	src      string
	root     node
	measures []string
}

// Parse compiles a formula. Errors carry the 1-based character position.
func Parse(src string) (*Expr, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, measures: map[string]struct{}{}}
	if p.peek().kind == tokEOF {
		return nil, fmt.Errorf("empty formula")
	}
	root, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tokEOF {
		return nil, fmt.Errorf("unexpected %s at position %d", t.describe(), t.pos)
	}
	ms := make([]string, 0, len(p.measures))
	for m := range p.measures {
		ms = append(ms, m)
	}
	sort.Strings(ms)
	return &Expr{src: src, root: root, measures: ms}, nil
}

// MustParse is like Parse but panics on error. Use it for constants.
func MustParse(src string) *Expr {
	e, err := Parse(src)
	if err != nil {
		panic("expr: " + err.Error())
	}
	return e
}

// Eval evaluates the formula against env. The result is NaN when any
// division by zero occurs.
func (e *Expr) Eval(env Env) float64 { return e.root.eval(env) }

// Measures returns the sorted, de-duplicated measure names the formula uses.
// The returned slice must not be modified.
func (e *Expr) Measures() []string { return e.measures }

// Source returns the formula exactly as it was written.
func (e *Expr) Source() string { return e.src }

// String returns a fully parenthesised canonical form, useful for
// checking operator precedence.
func (e *Expr) String() string { return e.root.String() }

// parser is a recursive-descent parser over a token slice.
type parser struct {
	toks     []token
	i        int
	measures map[string]struct{}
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
		return t, fmt.Errorf("expected %s but found %s at position %d", what, t.describe(), t.pos)
	}
	return t, nil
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
		left = binNode{op: t.text[0], l: left, r: right}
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
		left = binNode{op: t.text[0], l: left, r: right}
	}
}

// parseFactor: number | call | "(" expr ")" | "-" factor
func (p *parser) parseFactor() (node, error) {
	t := p.next()
	switch t.kind {
	case tokNumber:
		return numNode{v: t.num}, nil
	case tokMinus:
		x, err := p.parseFactor()
		if err != nil {
			return nil, err
		}
		return negNode{x: x}, nil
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
		return nil, fmt.Errorf("unexpected %s at position %d", t.describe(), t.pos)
	}
}

// parseCall: ("sum"|"avg") "(" ident ")" | "count" "(" ")"
func (p *parser) parseCall(name token) (node, error) {
	fn := strings.ToLower(name.text)
	switch fn {
	case "sum", "avg", "count":
	default:
		if p.peek().kind != tokLParen {
			return nil, fmt.Errorf("bare measure %q at position %d (did you mean sum(%s)?)", name.text, name.pos, name.text)
		}
		return nil, fmt.Errorf("unknown function %q at position %d (want sum, avg or count)", name.text, name.pos)
	}
	if _, err := p.expect(tokLParen, `"(" after `+fn); err != nil {
		return nil, err
	}
	if fn == "count" {
		if _, err := p.expect(tokRParen, `")"`); err != nil {
			return nil, err
		}
		return countNode{}, nil
	}
	arg, err := p.expect(tokIdent, "a measure name")
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(tokRParen, `")"`); err != nil {
		return nil, err
	}
	p.measures[arg.text] = struct{}{}
	if fn == "avg" {
		return avgNode{measure: arg.text}, nil
	}
	return sumNode{measure: arg.text}, nil
}
