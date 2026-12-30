// Package py has the bits of Python that the picopaas command line's output depends on: JSON values with their key order,
// str() and repr(), shell quoting and timestamps.
package py

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Int is an integer of any size, in decimal.
type Int string

// Float is a JSON number with a fraction or an exponent.
type Float float64

// Obj is a JSON object in its original order.
type Obj []Field

type Field struct {
	K string
	V any
}

// Get returns the value and whether the key is there.
func (o Obj) Get(key string) (any, bool) {
	for _, f := range o {
		if f.K == key {
			return f.V, true
		}
	}
	return nil, false
}

func (o *Obj) Set(k string, v any) {
	for i := range *o {
		if (*o)[i].K == k {
			(*o)[i].V = v
			return
		}
	}
	*o = append(*o, Field{k, v})
}

var errJSON = errors.New("not valid JSON")

// Decode reads one JSON value: nil, bool, Int, Float, string, []any or Obj.
func Decode(data []byte) (any, error) {
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	if !utf8.Valid(data) || !json.Valid(data) { // Valid also refuses very deep nesting
		return nil, errJSON
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return decode(d)
}

func decode(d *json.Decoder) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t := t.(type) {
	case json.Number:
		if strings.ContainsAny(string(t), ".eE") {
			f, _ := strconv.ParseFloat(string(t), 64) // too large is infinite, as in Python
			return Float(f), nil
		}
		n, _ := new(big.Int).SetString(string(t), 10)
		return Int(n.String()), nil
	case json.Delim:
		if t == '[' {
			list := []any{}
			for d.More() {
				v, err := decode(d)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			_, err = d.Token()
			return list, err
		}
		o := Obj{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return nil, err
			}
			v, err := decode(d)
			if err != nil {
				return nil, err
			}
			o.Set(k.(string), v)
		}
		_, err = d.Token()
		return o, err
	}
	return t, nil
}

// JSON writes v compactly with non-ASCII text as it is, which is what httpx sends as a request body.
func JSON(v any) string { return encode(v, false, -1) }

// Indented is json.dumps(v, indent=2).
func Indented(v any) string { return encode(v, true, 0) }

// encode indents by two spaces per level, or writes everything on one line if level is negative.
func encode(v any, ascii bool, level int) string {
	list := func(open, end string, items []string) string {
		if len(items) == 0 {
			return open + end
		}
		if level < 0 {
			return open + strings.Join(items, ",") + end
		}
		pad := "\n" + strings.Repeat("  ", level+1)
		return open + pad + strings.Join(items, ","+pad) + pad[:len(pad)-2] + end
	}
	next, colon := level+1, ": "
	if level < 0 {
		next, colon = level, ":"
	}
	var items []string
	switch v := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(v)
	case Float:
		switch s := Str(v); s {
		case "inf":
			return "Infinity"
		case "-inf":
			return "-Infinity"
		default:
			return s
		}
	case string:
		return quote(v, ascii)
	case []string:
		for _, x := range v {
			items = append(items, quote(x, ascii))
		}
		return list("[", "]", items)
	case []any:
		for _, x := range v {
			items = append(items, encode(x, ascii, next))
		}
		return list("[", "]", items)
	case Obj:
		for _, f := range v {
			items = append(items, quote(f.K, ascii)+colon+encode(f.V, ascii, next))
		}
		return list("{", "}", items)
	}
	return fmt.Sprint(v) // Int
}

func quote(s string, ascii bool) string {
	var b strings.Builder
	b.WriteByte('"')
	for i, r := range s {
		switch {
		case r == utf8.RuneError && s[i] != 0xef:
			b.WriteByte(s[i]) // not UTF-8; the caller checks for it
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\f':
			b.WriteString(`\f`)
		case r == '\b':
			b.WriteString(`\b`)
		case r < ' ' || ascii && r >= 0x7f && r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		case ascii && r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xd800+r>>10, 0xdc00+r&0x3ff)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
