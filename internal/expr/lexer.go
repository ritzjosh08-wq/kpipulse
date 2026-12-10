package expr

import (
	"fmt"
	"strconv"
	"unicode"
)

// tokenKind classifies a lexical token.
type tokenKind int

const (
	tokEOF tokenKind = iota
	tokNumber
	tokIdent
	tokPlus
	tokMinus
	tokStar
	tokSlash
	tokLParen
	tokRParen
)

// token is one lexical unit of a formula. Pos is the 1-based character
// position of its first rune, used in error messages.
type token struct {
	kind tokenKind
	text string
	num  float64
	pos  int
}

// describe renders a token for error messages, e.g. `")"` or `end of input`.
func (t token) describe() string {
	if t.kind == tokEOF {
		return "end of input"
	}
	return strconv.Quote(t.text)
}

// lex turns a formula into tokens. It is a hand-written scanner: one pass
// over the runes, no regular expressions.
func lex(src string) ([]token, error) {
	runes := []rune(src)
	var toks []token
	i := 0
	for i < len(runes) {
		r := runes[i]
		pos := i + 1
		switch {
		case unicode.IsSpace(r):
			i++
		case r == '+':
			toks = append(toks, token{kind: tokPlus, text: "+", pos: pos})
			i++
		case r == '-':
			toks = append(toks, token{kind: tokMinus, text: "-", pos: pos})
			i++
		case r == '*':
			toks = append(toks, token{kind: tokStar, text: "*", pos: pos})
			i++
		case r == '/':
			toks = append(toks, token{kind: tokSlash, text: "/", pos: pos})
			i++
		case r == '(':
			toks = append(toks, token{kind: tokLParen, text: "(", pos: pos})
			i++
		case r == ')':
			toks = append(toks, token{kind: tokRParen, text: ")", pos: pos})
			i++
		case unicode.IsDigit(r) || r == '.':
			start := i
			dots := 0
			for i < len(runes) && (unicode.IsDigit(runes[i]) || runes[i] == '.') {
				if runes[i] == '.' {
					dots++
				}
				i++
			}
			text := string(runes[start:i])
			v, err := strconv.ParseFloat(text, 64)
			if dots > 1 || err != nil {
				return nil, fmt.Errorf("invalid number %q at position %d", text, pos)
			}
			toks = append(toks, token{kind: tokNumber, text: text, num: v, pos: pos})
		case unicode.IsLetter(r) || r == '_':
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_') {
				i++
			}
			toks = append(toks, token{kind: tokIdent, text: string(runes[start:i]), pos: pos})
		default:
			return nil, fmt.Errorf("unexpected character %q at position %d", r, pos)
		}
	}
	toks = append(toks, token{kind: tokEOF, pos: len(runes) + 1})
	return toks, nil
}
