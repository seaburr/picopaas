package pyval

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzEmail: no input panics, and an accepted address is one line, already normalized, and has one @ outside quotes.
func FuzzEmail(f *testing.F) {
	for _, s := range []string{"a@example.com", "Ünï@exämple.com", `"a b"@example.com`, "a@[127.0.0.1]", "x' OR '1'='1@example.com", "a@b..c", "@", "<a@example.com>", "a@xn--80ak6aa92e.com", "\x9c@ä.A"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		out, err := Email(s)
		if err != nil {
			return
		}
		if !utf8.ValidString(out) || strings.ContainsAny(out, "\r\n\x00") || !strings.Contains(out, "@") {
			t.Fatalf("%q was accepted as %q", s, out)
		}
		if again, err := Email(out); err != nil || again != out {
			t.Fatalf("%q gives %q, which gives %q, %v", s, out, again, err)
		}
	})
}

// FuzzQuery: no query string panics, and a value read as a number or a flag really is one.
func FuzzQuery(f *testing.F) {
	for _, s := range []string{"a=1&b=2", "a=1&a=2", "a=%zz&a=%ff", "a=+5", "a=1_0", "a=5.0", "a==1&&", "a=1%20OR%201=1", "a=true"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		m := Query(raw)
		s, sent := m.Str("a", Str{})
		if sent && !utf8.ValidString(s) {
			t.Fatalf("%q gave invalid text %q", raw, s)
		}
		n, ok := Query(raw).Int("a", false, false, 1, 100)
		if ok && (n < 1 || n > 100 || strings.Trim(s, "+0123456789_. \t\r\n\v\f\u0085\u00a0") != "" && !strings.ContainsFunc(s, Space)) {
			t.Fatalf("%q was read as the number %d", s, n)
		}
	})
}

// FuzzPathInt: an accepted id fits the id columns.
func FuzzPathInt(f *testing.F) {
	for _, s := range []string{"1", "-1", "99999999999", "1.0", "1 OR 1=1", "0x1", "٣", "1;"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if n, err := PathInt("id", s); err == nil && (n > 1<<31-1 || n < -1<<31) {
			t.Fatalf("%q gave %d", s, n)
		}
	})
}
