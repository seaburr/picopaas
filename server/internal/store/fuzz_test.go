package store

import (
	"regexp"
	"strings"
	"testing"
)

var numbered = regexp.MustCompile(`\$\d+`)

// FuzzTranslate: PostgreSQL's form of a query must have the same text in quotes and one numbered place per ?, in order.
func FuzzTranslate(f *testing.F) {
	for _, q := range []string{"SELECT ? FROM `t`", "'?' ?", "'it''s ?' = ?", "`a` IN (?, ?)", "'`' `", "'", "é?"} {
		f.Add(q)
	}
	f.Fuzz(func(t *testing.T, q string) {
		if strings.ContainsAny(q, "$\"") {
			t.Skip() // the common form has neither, and they would be ambiguous here
		}
		in, out := strings.Split(q, "'"), strings.Split(translate(q), "'")
		if len(in) != len(out) {
			t.Fatalf("%q became %q: the quotes changed", q, translate(q))
		}
		n := 0
		for i := range in {
			if i%2 == 1 { // inside quotes
				if in[i] != out[i] {
					t.Fatalf("%q became %q: quoted text changed", q, translate(q))
				}
				continue
			}
			back := numbered.ReplaceAllStringFunc(out[i], func(string) string { n++; return "?" })
			// a digit right after a ? would read as part of the number; no query has one
			if strings.ReplaceAll(back, `"`, "`") != in[i] && !regexp.MustCompile(`\?\d`).MatchString(in[i]) {
				t.Fatalf("%q became %q", q, translate(q))
			}
		}
		if want := strings.Count(strings.Join(outside(in), ""), "?"); n != want {
			t.Fatalf("%q became %q: %d places, want %d", q, translate(q), n, want)
		}
	})
}

func outside(parts []string) (out []string) {
	for i := 0; i < len(parts); i += 2 {
		out = append(out, parts[i])
	}
	return out
}
