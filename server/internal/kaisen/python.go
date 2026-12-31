package kaisen

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
)

// Python's ways with text and stored values that builds depend on.

// lines is str.splitlines(keepends=True), which knows more line breaks than \n.
func lines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		switch r {
		case '\r':
			if i < len(s) && s[i] == '\n' {
				i++
			}
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
		default:
			continue
		}
		out = append(out, s[start:i])
		start = i
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// bare is a line without its line break.
func bare(line string) string {
	if s, ok := strings.CutSuffix(line, "\r\n"); ok {
		return s
	}
	if r, n := utf8.DecodeLastRuneInString(line); n > 0 && strings.ContainsRune("\r\n\v\f\x1c\x1d\x1e\u0085\u2028\u2029", r) {
		return line[:len(line)-n]
	}
	return line
}

// bareLines is str.splitlines().
func bareLines(s string) []string {
	all := lines(s)
	for i := range all {
		all[i] = bare(all[i])
	}
	return all
}

// clean is str.strip().
func clean(s string) string { return pyval.Strip(s) }

// cleanEnd is str.rstrip().
func cleanEnd(s string) string { return strings.TrimRightFunc(s, pyval.Space) }

func number(v any) (float64, bool) {
	switch v := v.(type) {
	case bool:
		return map[bool]float64{true: 1}[v], true
	case int64:
		return float64(v), true
	case float64:
		return v, true
	case *big.Int:
		f, _ := new(big.Float).SetInt(v).Float64()
		return f, true
	}
	return 0, false
}

// off reports whether a setting is null, false or 0.
func off(v any) bool {
	n, ok := number(v)
	return v == nil || ok && n == 0
}

// repr is Python's repr() of a value from JSON.
func repr(v any) string {
	list := func(open, end string, n int, at func(int) string) string {
		all := make([]string, n)
		for i := range all {
			all[i] = at(i)
		}
		return open + strings.Join(all, ", ") + end
	}
	switch v := v.(type) {
	case string:
		return pyval.Repr(v)
	case []any:
		return list("[", "]", len(v), func(i int) string { return repr(v[i]) })
	case pyjson.Obj:
		return list("{", "}", len(v), func(i int) string { return pyval.Repr(v[i].K) + ": " + repr(v[i].V) })
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return strings.TrimPrefix(strings.ToLower(strconv.FormatFloat(v, 'f', -1, 64)), "+")
		}
	}
	return show(v)
}

// indented is json.dumps(v, indent=2).
func indented(v any) string {
	var b strings.Builder
	var write func(v any, in string)
	write = func(v any, in string) {
		block := func(open, end byte, n int, item func(int)) {
			b.WriteByte(open)
			for i := range n {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString("\n" + in + "  ")
				item(i)
			}
			if n > 0 {
				b.WriteString("\n" + in)
			}
			b.WriteByte(end)
		}
		switch v := v.(type) {
		case pyjson.Obj:
			block('{', '}', len(v), func(i int) { b.WriteString(dumps(v[i].K) + ": "); write(v[i].V, in+"  ") })
		case []any:
			block('[', ']', len(v), func(i int) { write(v[i], in+"  ") })
		default:
			b.WriteString(dumps(v))
		}
	}
	write(v, "")
	return b.String()
}
