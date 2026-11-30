// Package core holds the JS-compatibility primitives the port depends on.
//
// Everything the Node collector persists as JSON text (train_state.state_json,
// predictions.features_json, service_alerts.raw_json, relevant hashes, ...)
// was produced by JSON.stringify. To keep those bytes identical, this file
// re-implements JSON.stringify's observable behaviour: insertion-ordered
// objects (with JS's "array-index keys first" rule), ECMAScript
// Number::toString formatting, and JSON.stringify's string escaping.
package core

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// KV is one property of an ordered JS object.
type KV struct {
	K string
	V any
}

// Obj is an insertion-ordered JS object. Values may be: nil (null), bool,
// float64, int, int64, string, []any, Obj, *Obj, Raw, Undefined, or the
// nullable helpers (NullF, NullS, NullI).
type Obj []KV

// Raw is pre-serialized JSON emitted verbatim.
type Raw string

// undefinedT marks a property JSON.stringify would drop (value undefined).
type undefinedT struct{}

// Undefined is dropped from objects and serialized as null inside arrays,
// exactly like JS undefined.
var Undefined = undefinedT{}

// Get returns the value of key k (and whether it exists).
func (o Obj) Get(k string) (any, bool) {
	for i := range o {
		if o[i].K == k {
			return o[i].V, true
		}
	}
	return nil, false
}

// isArrayIndex reports whether k is a canonical array index ("0".."4294967294").
func isArrayIndex(k string) (uint64, bool) {
	if k == "" || len(k) > 10 {
		return 0, false
	}
	if len(k) > 1 && k[0] == '0' {
		return 0, false
	}
	var n uint64
	for i := 0; i < len(k); i++ {
		c := k[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + uint64(c-'0')
	}
	if n >= 4294967295 {
		return 0, false
	}
	return n, true
}

// jsOrder reorders properties the way a JS object enumerates them:
// integer-like keys ascending first, then the rest in insertion order.
func jsOrder(o Obj) Obj {
	hasIdx := false
	for _, kv := range o {
		if _, ok := isArrayIndex(kv.K); ok {
			hasIdx = true
			break
		}
	}
	if !hasIdx {
		return o
	}
	var idx, rest Obj
	for _, kv := range o {
		if _, ok := isArrayIndex(kv.K); ok {
			idx = append(idx, kv)
		} else {
			rest = append(rest, kv)
		}
	}
	sort.SliceStable(idx, func(i, j int) bool {
		a, _ := isArrayIndex(idx[i].K)
		b, _ := isArrayIndex(idx[j].K)
		return a < b
	})
	return append(idx, rest...)
}

// FormatNumber renders a float64 exactly like ECMAScript Number::toString.
func FormatNumber(x float64) string {
	if math.IsNaN(x) {
		return "NaN"
	}
	if math.IsInf(x, 1) {
		return "Infinity"
	}
	if math.IsInf(x, -1) {
		return "-Infinity"
	}
	if x == 0 {
		return "0"
	}
	if x == math.Trunc(x) && x > -1e15 && x < 1e15 {
		return strconv.FormatInt(int64(x), 10) // exact integer fast path
	}
	neg := x < 0
	if neg {
		x = -x
	}
	// shortest round-trip digits + decimal exponent
	e := strconv.FormatFloat(x, 'e', -1, 64) // d.ddddde±XX
	mant, expS, _ := strings.Cut(e, "e")
	digits := strings.Replace(mant, ".", "", 1)
	exp, _ := strconv.Atoi(expS)
	k := len(digits)
	n := exp + 1 // position of decimal point relative to digits
	var s string
	switch {
	case k <= n && n <= 21:
		s = digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		s = digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		s = "0." + strings.Repeat("0", -n) + digits
	default:
		sign := "+"
		if n-1 < 0 {
			sign = "-"
		}
		ee := n - 1
		if ee < 0 {
			ee = -ee
		}
		if k == 1 {
			s = digits + "e" + sign + strconv.Itoa(ee)
		} else {
			s = digits[:1] + "." + digits[1:] + "e" + sign + strconv.Itoa(ee)
		}
	}
	if neg {
		return "-" + s
	}
	return s
}

// JSRound is Math.round: round half toward +Infinity.
func JSRound(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return x
	}
	f := math.Floor(x)
	if x-f >= 0.5 {
		f++
	}
	if f == 0 && math.Signbit(x) {
		return math.Copysign(0, -1)
	}
	return f
}

// Round2 mirrors Math.round(x*100)/100 and similar decimal rounding idioms.
func RoundTo(x float64, scale float64) float64 { return JSRound(x*scale) / scale }

func writeJSONString(b *strings.Builder, s string) {
	b.WriteByte('"')
	plain := true
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == '"' || c == '\\' || c >= utf8.RuneSelf {
			plain = false
			break
		}
	}
	if plain {
		b.WriteString(s)
		b.WriteByte('"')
		return
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"':
				b.WriteString(`\"`)
			case '\\':
				b.WriteString(`\\`)
			case '\b':
				b.WriteString(`\b`)
			case '\f':
				b.WriteString(`\f`)
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case '\t':
				b.WriteString(`\t`)
			default:
				if c < 0x20 {
					fmt.Fprintf(b, `\u%04x`, c)
				} else {
					b.WriteByte(c)
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// invalid byte: a JS string can't hold it; Node would have
			// decoded it to U+FFFD on the way in
			b.WriteString("�")
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	b.WriteByte('"')
}

// Stringify is JSON.stringify(v) for the value shapes described on Obj.
func Stringify(v any) string {
	var b strings.Builder
	writeValue(&b, v, false)
	return b.String()
}

func writeValue(b *strings.Builder, v any, inArray bool) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case undefinedT:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			b.WriteString("null")
		} else {
			b.WriteString(FormatNumber(t))
		}
	case float32:
		writeValue(b, float64(t), inArray)
	case int:
		b.WriteString(FormatNumber(float64(t)))
	case int64:
		b.WriteString(FormatNumber(float64(t)))
	case string:
		writeJSONString(b, t)
	case Raw:
		b.WriteString(string(t))
	case NullF:
		if t.Valid {
			writeValue(b, t.V, inArray)
		} else {
			b.WriteString("null")
		}
	case NullS:
		if t.Valid {
			writeJSONString(b, t.V)
		} else {
			b.WriteString("null")
		}
	case *float64:
		if t == nil {
			b.WriteString("null")
		} else {
			writeValue(b, *t, inArray)
		}
	case *string:
		if t == nil {
			b.WriteString("null")
		} else {
			writeJSONString(b, *t)
		}
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeValue(b, e, true)
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSONString(b, e)
		}
		b.WriteByte(']')
	case Obj:
		writeObj(b, t)
	case *Obj:
		if t == nil {
			b.WriteString("null")
		} else {
			writeObj(b, *t)
		}
	default:
		panic(fmt.Sprintf("jsjson: unsupported type %T", v))
	}
}

func writeObj(b *strings.Builder, o Obj) {
	o = jsOrder(o)
	b.WriteByte('{')
	first := true
	for _, kv := range o {
		if _, skip := kv.V.(undefinedT); skip {
			continue
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		writeJSONString(b, kv.K)
		b.WriteByte(':')
		writeValue(b, kv.V, false)
	}
	b.WriteByte('}')
}

// ---------------------------------------------------------------- parsing

// ParseJSON is JSON.parse producing ordered values: Obj, []any, float64,
// string, bool, nil. Duplicate keys keep the first position and the last
// value, like a JS object.
func ParseJSON(s string) (any, error) {
	p := &parser{s: s}
	p.skipWS()
	// JSON.parse strips no BOM; a leading BOM is a syntax error in JS too
	v, err := p.value(0)
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.i != len(p.s) {
		return nil, fmt.Errorf("unexpected trailing data at %d", p.i)
	}
	return v, nil
}

type parser struct {
	s string
	i int
}

func (p *parser) skipWS() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *parser) value(depth int) (any, error) {
	if depth > 10000 {
		return nil, fmt.Errorf("too deep")
	}
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("unexpected end")
	}
	switch c := p.s[p.i]; {
	case c == '{':
		p.i++
		var o Obj
		var index map[string]int
		p.skipWS()
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			return Obj{}, nil
		}
		for {
			p.skipWS()
			if p.i >= len(p.s) || p.s[p.i] != '"' {
				return nil, fmt.Errorf("expected key at %d", p.i)
			}
			k, err := p.str()
			if err != nil {
				return nil, err
			}
			p.skipWS()
			if p.i >= len(p.s) || p.s[p.i] != ':' {
				return nil, fmt.Errorf("expected : at %d", p.i)
			}
			p.i++
			p.skipWS()
			v, err := p.value(depth + 1)
			if err != nil {
				return nil, err
			}
			at := -1
			if index != nil {
				if x, ok := index[k]; ok {
					at = x
				}
			} else {
				for j := range o {
					if o[j].K == k {
						at = j
						break
					}
				}
			}
			if at >= 0 {
				o[at].V = v
			} else {
				if index != nil {
					index[k] = len(o)
				} else if len(o) >= 64 {
					index = make(map[string]int, 32)
					for j := range o {
						index[o[j].K] = j
					}
					index[k] = len(o)
				}
				o = append(o, KV{k, v})
			}
			p.skipWS()
			if p.i >= len(p.s) {
				return nil, fmt.Errorf("unexpected end in object")
			}
			if p.s[p.i] == ',' {
				p.i++
				continue
			}
			if p.s[p.i] == '}' {
				p.i++
				if o == nil {
					o = Obj{}
				}
				return jsOrder(o), nil
			}
			return nil, fmt.Errorf("expected , or } at %d", p.i)
		}
	case c == '[':
		p.i++
		arr := []any{}
		p.skipWS()
		if p.i < len(p.s) && p.s[p.i] == ']' {
			p.i++
			return arr, nil
		}
		for {
			p.skipWS()
			v, err := p.value(depth + 1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
			p.skipWS()
			if p.i >= len(p.s) {
				return nil, fmt.Errorf("unexpected end in array")
			}
			if p.s[p.i] == ',' {
				p.i++
				continue
			}
			if p.s[p.i] == ']' {
				p.i++
				return arr, nil
			}
			return nil, fmt.Errorf("expected , or ] at %d", p.i)
		}
	case c == '"':
		return p.str()
	case c == 't':
		if strings.HasPrefix(p.s[p.i:], "true") {
			p.i += 4
			return true, nil
		}
	case c == 'f':
		if strings.HasPrefix(p.s[p.i:], "false") {
			p.i += 5
			return false, nil
		}
	case c == 'n':
		if strings.HasPrefix(p.s[p.i:], "null") {
			p.i += 4
			return nil, nil
		}
	case c == '-' || (c >= '0' && c <= '9'):
		return p.num()
	}
	return nil, fmt.Errorf("unexpected token at %d", p.i)
}

func (p *parser) num() (any, error) {
	start := p.i
	if p.s[p.i] == '-' {
		p.i++
	}
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("bad number")
	}
	if p.s[p.i] == '0' {
		p.i++
	} else if p.s[p.i] >= '1' && p.s[p.i] <= '9' {
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
		}
	} else {
		return nil, fmt.Errorf("bad number")
	}
	if p.i < len(p.s) && p.s[p.i] == '.' {
		p.i++
		d := p.i
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
		}
		if d == p.i {
			return nil, fmt.Errorf("bad number")
		}
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		p.i++
		if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
			p.i++
		}
		d := p.i
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
		}
		if d == p.i {
			return nil, fmt.Errorf("bad number")
		}
	}
	f, err := strconv.ParseFloat(p.s[start:p.i], 64)
	if err != nil {
		// out of range parses to ±Inf in JS
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return f, nil
		}
		return nil, err
	}
	return f, nil
}

func (p *parser) str() (string, error) {
	p.i++ // opening quote
	// fast path: no escapes → substring, no allocation
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == '"' {
			out := p.s[start:p.i]
			p.i++
			if !utf8.ValidString(out) {
				out = strings.ToValidUTF8(out, "\uFFFD")
			}
			return out, nil
		}
		if c == '\\' || c < 0x20 {
			break
		}
		p.i++
	}
	var b strings.Builder
	b.WriteString(p.s[start:p.i])
	for {
		if p.i >= len(p.s) {
			return "", fmt.Errorf("unterminated string")
		}
		c := p.s[p.i]
		if c == '"' {
			p.i++
			out := b.String()
			if !utf8.ValidString(out) {
				out = strings.ToValidUTF8(out, "\uFFFD")
			}
			return out, nil
		}
		if c < 0x20 {
			return "", fmt.Errorf("control char in string")
		}
		if c != '\\' {
			j := p.i + 1
			for j < len(p.s) && p.s[j] != '"' && p.s[j] != '\\' && p.s[j] >= 0x20 {
				j++
			}
			b.WriteString(p.s[p.i:j])
			p.i = j
			continue
		}
		p.i++
		if p.i >= len(p.s) {
			return "", fmt.Errorf("bad escape")
		}
		e := p.s[p.i]
		p.i++
		switch e {
		case '"', '\\', '/':
			b.WriteByte(e)
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			r, err := p.hex4()
			if err != nil {
				return "", err
			}
			if utf16.IsSurrogate(r) {
				if r < 0xdc00 && strings.HasPrefix(p.s[p.i:], `\u`) {
					save := p.i
					p.i += 2
					r2, err := p.hex4()
					if err == nil && r2 >= 0xdc00 && r2 <= 0xdfff {
						b.WriteRune(utf16.DecodeRune(r, r2))
						continue
					}
					p.i = save
				}
				b.WriteRune(utf8.RuneError)
				continue
			}
			b.WriteRune(r)
		default:
			return "", fmt.Errorf("bad escape")
		}
	}
}

func (p *parser) hex4() (rune, error) {
	if p.i+4 > len(p.s) {
		return 0, fmt.Errorf("bad \\u escape")
	}
	n, err := strconv.ParseUint(p.s[p.i:p.i+4], 16, 32)
	if err != nil {
		return 0, err
	}
	p.i += 4
	return rune(n), nil
}

// ---------------------------------------------------------------- JS string ops

// JSString is String(v) for JSON-shaped values.
func JSString(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case undefinedT:
		return "undefined"
	case bool:
		if t {
			return "true"
		}
		return "false"
	case float64:
		return FormatNumber(t)
	case string:
		return t
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			if e == nil {
				parts[i] = ""
			} else {
				parts[i] = JSString(e)
			}
		}
		return strings.Join(parts, ",")
	case Obj:
		return "[object Object]"
	}
	return fmt.Sprint(v)
}

// UTF16Len is s.length.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// UTF16Slice is s.slice(0, n) with the result re-encoded to UTF-8 the way
// node:sqlite would store it (a split surrogate pair becomes U+FFFD).
func UTF16Slice(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if count+w > n {
			if count < n { // half a surrogate pair fits
				return s[:i] + "�"
			}
			return s[:i]
		}
		count += w
	}
	return s
}

// Truthy is JS truthiness for JSON values.
func Truthy(v any) bool {
	switch t := v.(type) {
	case nil, undefinedT:
		return false
	case bool:
		return t
	case float64:
		return t != 0 && !math.IsNaN(t)
	case string:
		return t != ""
	}
	return true
}

// ToNumber is Number(v) for JSON values.
func ToNumber(v any) float64 {
	switch t := v.(type) {
	case nil:
		return 0
	case bool:
		if t {
			return 1
		}
		return 0
	case float64:
		return t
	case string:
		return StringToNumber(t)
	}
	return math.NaN()
}

// StringToNumber is Number(str): trimmed, empty -> 0, decimal/hex/Infinity.
func StringToNumber(s string) float64 {
	t := strings.TrimFunc(s, isJSWhitespace)
	if t == "" {
		return 0
	}
	switch t {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(t) > 2 && t[0] == '0' && (t[1] == 'x' || t[1] == 'X' || t[1] == 'o' || t[1] == 'O' || t[1] == 'b' || t[1] == 'B') {
		base := 16
		switch t[1] {
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		n, err := strconv.ParseUint(t[2:], base, 64)
		if err != nil {
			return math.NaN()
		}
		return float64(n)
	}
	// StrDecimalLiteral: digits, optional fraction, optional exponent
	valid := false
	i := 0
	if i < len(t) && (t[i] == '+' || t[i] == '-') {
		i++
	}
	digitsBefore := 0
	for i < len(t) && t[i] >= '0' && t[i] <= '9' {
		i++
		digitsBefore++
	}
	digitsAfter := 0
	if i < len(t) && t[i] == '.' {
		i++
		for i < len(t) && t[i] >= '0' && t[i] <= '9' {
			i++
			digitsAfter++
		}
	}
	valid = digitsBefore+digitsAfter > 0
	if valid && i < len(t) && (t[i] == 'e' || t[i] == 'E') {
		i++
		if i < len(t) && (t[i] == '+' || t[i] == '-') {
			i++
		}
		d := 0
		for i < len(t) && t[i] >= '0' && t[i] <= '9' {
			i++
			d++
		}
		if d == 0 {
			valid = false
		}
	}
	if !valid || i != len(t) {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return f
		}
		return math.NaN()
	}
	return f
}

func isJSWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}
