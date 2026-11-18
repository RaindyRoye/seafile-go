package core

import (
	"strconv"
	"strings"
)

// jw writes compact JSON with explicit key order. Seafile serialises objects
// with jansson's JSON_SORT_KEYS, so every object we emit must list its keys in
// byte-wise ascending order and must not contain spaces.
type jw struct {
	b strings.Builder
	n int
}

func (w *jw) open()  { w.b.WriteByte('{'); w.n = 0 }
func (w *jw) close() { w.b.WriteByte('}') }

func (w *jw) sep() {
	if w.n > 0 {
		w.b.WriteByte(',')
	}
	w.n++
}

func (w *jw) key(k string) {
	w.sep()
	w.str(k)
	w.b.WriteByte(':')
}

func (w *jw) strField(k, v string) {
	w.key(k)
	w.str(v)
}

func (w *jw) intField(k string, v int64) {
	w.key(k)
	w.b.WriteString(strconv.FormatInt(v, 10))
}

func (w *jw) nullField(k string) {
	w.key(k)
	w.b.WriteString("null")
}

// str writes a JSON string the way jansson does: no HTML escaping, raw UTF-8,
// only quote/backslash/control characters escaped.
func (w *jw) str(s string) {
	w.b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			w.b.WriteString(`\"`)
		case '\\':
			w.b.WriteString(`\\`)
		case '\b':
			w.b.WriteString(`\b`)
		case '\f':
			w.b.WriteString(`\f`)
		case '\n':
			w.b.WriteString(`\n`)
		case '\r':
			w.b.WriteString(`\r`)
		case '\t':
			w.b.WriteString(`\t`)
		default:
			if c < 0x20 {
				w.b.WriteString(`\u00`)
				w.b.WriteByte(hexDigit(c >> 4))
				w.b.WriteByte(hexDigit(c & 0xf))
			} else {
				w.b.WriteByte(c)
			}
		}
	}
	w.b.WriteByte('"')
}

func hexDigit(v byte) byte {
	if v < 10 {
		return '0' + v
	}
	return 'a' + v - 10
}
