package argparse

import (
	"reflect"
	"strings"
	"testing"
)

// The comparison with Python's argparse is in internal/cli/golden_test.go.

func TestWrap(t *testing.T) {
	for _, c := range []struct {
		text  string
		width int
		want  []string
	}{
		{"goof-ball -- use the --b-option", 10, []string{"goof-ball", "-- use the", "--b-option"}},
		{"abcdefghijkl mno", 5, []string{"abcde", "fghij", "kl", "mno"}},
		{"ab-1defghijkl", 5, []string{"ab-", "1defg", "hijkl"}},
		{"one--two", 5, []string{"one--", "two"}},
		{"a well-known", 7, []string{"a well-", "known"}},
		{"", 5, nil},
	} {
		if got := wrap(c.text, c.width); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %q", c.text, got)
		}
	}
}

func TestSmallRules(t *testing.T) {
	if closest(strings.Repeat("a", 300), []string{"apps"}) != "" || closest("xyzzy", []string{"apps"}) != "" || closest("ap", []string{"apps", "app"}) != "app" {
		t.Error("closest")
	}
	p := New("p", "")
	p.Add(Action{Flags: []string{"-n"}, Int: true})
	p.Add(Action{Flags: []string{"-q"}, Kind: True})
	p.Add(Action{Dest: "x", Metavar: "THING"})
	for args, want := range map[string]string{
		"": "arguments are required: THING", "-qzz a": "unrecognized arguments: -zz", "-q\xff a": "unrecognized arguments: -\xff", "-q-n a": "argument -q: ignored explicit argument '-n'",
		"-n=x a": "argument -n: invalid int value: 'x'", "-q=1 a": "argument -q: ignored explicit argument '1'", "-qn": "argument -n: expected one argument",
	} {
		_, exit := p.Parse(strings.Fields(args), 80)
		if exit == nil || exit.Code != 2 || !strings.Contains(exit.Error(), want) {
			t.Errorf("%q: %v", args, exit)
		}
	}
	for _, args := range []string{"-qn5 a", "-qn=5 a", "a -q -n 5"} {
		if v, exit := p.Parse(strings.Fields(args), 80); exit != nil || v["n"] != Int("5") || v["q"] != true {
			t.Errorf("%q: %v %v", args, v, exit)
		}
	}
	if p.Subs() != nil {
		t.Error("no subcommands")
	}
}

func FuzzWrap(f *testing.F) {
	f.Add("a well-known --flag, it's", 7)
	f.Fuzz(func(t *testing.T, text string, width int) {
		if width < 1 || width > 200 {
			return
		}
		squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
		if got := squeeze(strings.Join(wrap(text, width), "")); got != squeeze(string([]rune(text))) {
			t.Errorf("%q became %q", text, got)
		}
	})
}
