package py

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Str is Python's str(v).
func Str(v any) string {
	switch v := v.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return v
	case Float:
		return float(float64(v))
	case []any:
		items := make([]string, len(v))
		for i, x := range v {
			items[i] = Repr(x)
		}
		return "[" + strings.Join(items, ", ") + "]"
	case Obj:
		items := make([]string, len(v))
		for i, f := range v {
			items[i] = Repr(f.K) + ": " + Repr(f.V)
		}
		return "{" + strings.Join(items, ", ") + "}"
	}
	return fmt.Sprint(v)
}

func float(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case f != 0 && (math.Abs(f) < 1e-4 || math.Abs(f) >= 1e16):
		return strconv.FormatFloat(f, 'e', -1, 64)
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// Repr is Python's repr(v).
func Repr(v any) string {
	s, ok := v.(string)
	if !ok {
		return Str(v)
	}
	q := '\''
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteRune(q)
	for i, r := range s {
		switch {
		case r == unicode.ReplacementChar && s[i] != 0xef: // a byte that isn't UTF-8
			fmt.Fprintf(&b, `\udc%02x`, s[i])
		case r == q || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r <= 0xff:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteRune(q)
	return b.String()
}

var shellSafe = regexp.MustCompile(`^[a-zA-Z0-9@%+=:,./_-]+$`)

// ShellQuote is shlex.quote.
func ShellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

var iso = regexp.MustCompile(`^(\d{4}-\d\d-\d\d)(?:\D(\d\d)(?::(\d\d)(?::(\d\d(?:[.,]\d+)?))?)?([+-]\d\d:\d\d(?::\d\d)?)?)?$`)

// ParseTime reads the extended ISO formats of datetime.fromisoformat ("2026-12-30T10:00:00.5+00:00" and shorter ones).
// Without an offset it's UTC.
func ParseTime(s string) (time.Time, bool) {
	m := iso.FindStringSubmatch(strings.ReplaceAll(s, "Z", "+00:00"))
	if m == nil {
		return time.Time{}, false
	}
	for i, zero := range []string{2: "00", 3: "00", 4: "00", 5: "+00:00"} {
		if m[i] == "" {
			m[i] = zero
		}
	}
	if len(m[5]) == len("+00:00") {
		m[5] += ":00"
	}
	t, err := time.Parse("2006-01-02 15:04:05 -07:00:00", m[1]+" "+m[2]+":"+m[3]+":"+strings.Replace(m[4], ",", ".", 1)+" "+m[5])
	return t, err == nil && t.Year() > 0
}
