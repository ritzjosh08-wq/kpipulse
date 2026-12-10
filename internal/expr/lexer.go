package expr

import (
	"fmt"
	"math"
	"strconv"
	"strings"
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
	tokComma
)

// token is one lexical unit of a formula. pos is the 1-based rune position
// of its first character, used in error messages.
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

var punct = map[rune]tokenKind{
	'+': tokPlus, '-': tokMinus, '*': tokStar, '/': tokSlash,
	'(': tokLParen, ')': tokRParen, ',': tokComma,
}

// lex turns a formula into tokens in a single pass over its runes.
func lex(src string) ([]token, error) {
	runes := []rune(src)
	var toks []token
	for i := 0; i < len(runes); {
		r := runes[i]
		pos := i + 1
		if unicode.IsSpace(r) {
			i++
			continue
		}
		if k, ok := punct[r]; ok {
			toks = append(toks, token{kind: k, text: string(r), pos: pos})
			i++
			continue
		}
		switch {
		case isDigit(r) || r == '.':
			end, err := scanNumber(runes, i)
			text := string(runes[i:end])
			if err != nil {
				return nil, synErr(src, pos, "invalid number %q", text)
			}
			v, perr := strconv.ParseFloat(text, 64)
			if perr != nil || math.IsInf(v, 0) {
				return nil, synErr(src, pos, "invalid number %q", text)
			}
			toks = append(toks, token{kind: tokNumber, text: text, num: v, pos: pos})
			i = end
		case unicode.IsLetter(r) || r == '_':
			start := i
			for i < len(runes) && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_') {
				i++
			}
			toks = append(toks, token{kind: tokIdent, text: string(runes[start:i]), pos: pos})
		default:
			return nil, synErr(src, pos, "unexpected character %q", r)
		}
	}
	return append(toks, token{kind: tokEOF, pos: len(runes) + 1}), nil
}

func isDigit(r rune) bool { return r >= '0' && r <= '9' }

// scanNumber returns the end of a number starting at i:
// digits [ "." digits ] [ ("e"|"E") ["+"|"-"] digits ]. A second dot, as in
// 1..2, is reported as an error rather than silently split.
func scanNumber(runes []rune, i int) (int, error) {
	dots, digits := 0, 0
	for i < len(runes) && (isDigit(runes[i]) || runes[i] == '.') {
		if runes[i] == '.' {
			dots++
		} else {
			digits++
		}
		i++
	}
	if dots > 1 || digits == 0 {
		return i, fmt.Errorf("malformed number")
	}
	if i < len(runes) && (runes[i] == 'e' || runes[i] == 'E') {
		j := i + 1
		if j < len(runes) && (runes[j] == '+' || runes[j] == '-') {
			j++
		}
		if j < len(runes) && isDigit(runes[j]) {
			for j < len(runes) && isDigit(runes[j]) {
				j++
			}
			i = j
		}
	}
	return i, nil
}

// SyntaxError describes a formula that could not be parsed. Its message
// includes the 1-based position and a caret pointing at the problem:
//
//	unexpected ")" at position 10
//	sum(a) + )
//	         ^
type SyntaxError struct {
	Msg string // what went wrong, without position
	Pos int    // 1-based rune position
	Src string // the formula
}

// Error implements error.
func (e *SyntaxError) Error() string {
	if strings.TrimSpace(e.Src) == "" {
		return e.Msg
	}
	// Replace control whitespace so the caret lines up with the snippet.
	line := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, e.Src)
	return fmt.Sprintf("%s at position %d\n%s\n%s^", e.Msg, e.Pos, line, strings.Repeat(" ", max(e.Pos-1, 0)))
}

func synErr(src string, pos int, format string, args ...any) *SyntaxError {
	return &SyntaxError{Msg: fmt.Sprintf(format, args...), Pos: pos, Src: src}
}
