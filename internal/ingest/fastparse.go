package ingest

import (
	"strconv"
	"time"
	"unicode/utf8"
)

// fastParser decodes the canonical point shape
//
//	{"metric":"…","ts":"RFC 3339" | number,"value":number,"dims":{"k":"v",…}}
//
// without reflection, interning metric names and dimension strings across
// the lines of one request. It is deliberately strict: on anything it does
// not fully understand (escapes, non-ASCII text that is not valid UTF-8,
// unknown or repeated keys, nulls, nested values, odd numbers) it reports
// ok=false and the caller falls back to encoding/json, so both paths
// accept exactly the same inputs with the same results. FuzzFastParse
// checks that equivalence.
type fastParser struct {
	b      []byte
	i      int
	intern map[string]string
}

const maxInternedStrings = 4096

func (f *fastParser) str(b []byte) string {
	if f.intern == nil {
		return string(b)
	}
	if s, ok := f.intern[string(b)]; ok {
		return s
	}
	s := string(b)
	if len(f.intern) < maxInternedStrings {
		f.intern[s] = s
	}
	return s
}

func (f *fastParser) ws() {
	for f.i < len(f.b) {
		switch f.b[f.i] {
		case ' ', '\t', '\n', '\r':
			f.i++
		default:
			return
		}
	}
}

func (f *fastParser) eat(c byte) bool {
	f.ws()
	if f.i < len(f.b) && f.b[f.i] == c {
		f.i++
		return true
	}
	return false
}

// rawString returns the bytes of a string without escapes.
func (f *fastParser) rawString() ([]byte, bool) {
	f.ws()
	if f.i >= len(f.b) || f.b[f.i] != '"' {
		return nil, false
	}
	start := f.i + 1
	ascii := true
	for j := start; j < len(f.b); j++ {
		c := f.b[j]
		switch {
		case c == '"':
			f.i = j + 1
			s := f.b[start:j]
			if !ascii && !utf8.Valid(s) {
				return nil, false // encoding/json would substitute U+FFFD
			}
			return s, true
		case c == '\\' || c < 0x20:
			return nil, false
		case c >= 0x80:
			ascii = false
		}
	}
	return nil, false
}

// number scans a JSON number (RFC 8259 grammar) and returns its bytes.
func (f *fastParser) number() ([]byte, bool) {
	f.ws()
	b, j := f.b, f.i
	start := j
	if j < len(b) && b[j] == '-' {
		j++
	}
	switch {
	case j < len(b) && b[j] == '0':
		j++
	case j < len(b) && b[j] >= '1' && b[j] <= '9':
		for j < len(b) && b[j] >= '0' && b[j] <= '9' {
			j++
		}
	default:
		return nil, false
	}
	if j < len(b) && b[j] == '.' {
		j++
		d := j
		for j < len(b) && b[j] >= '0' && b[j] <= '9' {
			j++
		}
		if j == d {
			return nil, false
		}
	}
	if j < len(b) && (b[j] == 'e' || b[j] == 'E') {
		j++
		if j < len(b) && (b[j] == '+' || b[j] == '-') {
			j++
		}
		d := j
		for j < len(b) && b[j] >= '0' && b[j] <= '9' {
			j++
		}
		if j == d {
			return nil, false
		}
	}
	f.i = j
	return b[start:j], true
}

func parseFloat(b []byte) (float64, bool) {
	v, err := strconv.ParseFloat(string(b), 64) // no allocation: the conversion does not escape
	return v, err == nil
}

// parse decodes one object into w. ok=false means "use encoding/json".
func (f *fastParser) parse(line []byte, w *wirePoint) (ok bool) {
	f.b, f.i = line, 0
	*w = wirePoint{}
	if !f.eat('{') {
		return false
	}
	var seen uint8
	if f.eat('}') {
		goto end
	}
	for {
		key, ok := f.rawString()
		if !ok || !f.eat(':') {
			return false
		}
		var bit uint8
		switch string(key) {
		case "metric":
			bit = 1
			s, ok := f.rawString()
			if !ok {
				return false
			}
			w.Metric = f.str(s)
		case "ts":
			bit = 2
			f.ws()
			if f.i < len(f.b) && f.b[f.i] == '"' {
				s, ok := f.rawString()
				if !ok {
					return false
				}
				t, err := time.Parse(time.RFC3339Nano, string(s))
				if err != nil {
					return false // let encoding/json produce the error
				}
				w.TS = wireTime(t)
			} else {
				n, ok := f.number()
				if !ok {
					return false
				}
				v, ok := parseFloat(n)
				if !ok {
					return false
				}
				w.TS = wireTime(unixToTime(v))
			}
		case "value":
			bit = 4
			n, ok := f.number()
			if !ok {
				return false
			}
			v, ok := parseFloat(n)
			if !ok {
				return false
			}
			w.Value = &v
		case "dims":
			bit = 8
			if !f.eat('{') {
				return false
			}
			w.Dims = make(map[string]string, 4)
			if !f.eat('}') {
				for {
					k, ok := f.rawString()
					if !ok || !f.eat(':') {
						return false
					}
					v, ok := f.rawString()
					if !ok {
						return false
					}
					ks := f.str(k)
					if _, dup := w.Dims[ks]; dup {
						return false
					}
					w.Dims[ks] = f.str(v)
					if f.eat(',') {
						continue
					}
					if f.eat('}') {
						break
					}
					return false
				}
			}
		default:
			return false // unknown key: encoding/json matches keys case-insensitively
		}
		if seen&bit != 0 {
			return false // repeated key
		}
		seen |= bit
		if f.eat(',') {
			continue
		}
		if f.eat('}') {
			break
		}
		return false
	}
end:
	f.ws()
	return f.i == len(f.b)
}
