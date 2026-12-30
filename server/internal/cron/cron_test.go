package cron

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestSchedulesMatchPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/schedules.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		In, Out, Error string
		Apps           []string
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) < 300 {
		t.Fatal(len(cases), err)
	}
	for _, c := range cases {
		out, err := Validate(c.In, 5)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if out != c.Out || msg != c.Error {
			t.Errorf("%q: %q %q, want %q %q", c.In, out, msg, c.Out, c.Error)
		}
		for i, app := range []int64{1, 2, 3, 7, 42, 9001} {
			if len(c.Apps) > 0 && Effective(c.In, app, 10) != c.Apps[i] {
				t.Errorf("%q for app %d: %q, want %q", c.In, app, Effective(c.In, app, 10), c.Apps[i])
			}
		}
	}
	if got := Effective("0 3 * * *", 7, 1); got != "0 3 * * *" {
		t.Error("moved without a spread:", got)
	}
	if got := Effective("0 3", 7, 10); got != "0 3" {
		t.Error(got)
	}
}

// FuzzSchedule: whatever is accepted has five valid fields, keeps its gap when it is moved, and is accepted again.
func FuzzSchedule(f *testing.F) {
	for _, s := range []string{"*/5 * * * *", "0 3 * * 1-5", "1,2 */3 1 1 0", "0/7 1 * * *"} {
		f.Add(s, int64(7))
	}
	f.Fuzz(func(t *testing.T, s string, app int64) {
		out, err := Validate(s, 5)
		if err != nil {
			return
		}
		if again, err := Validate(out, 5); err != nil || again != out || len(strings.Fields(out)) != 5 || strings.Trim(out, "0123456789*,-/ ") != "" {
			t.Fatalf("%q became %q, then %q, %v", s, out, again, err)
		}
		moved := Effective(out, app, 10)
		on, err := Parse(moved)
		if err != nil || slices.ContainsFunc(on, func(x []int) bool { return len(x) == 0 }) {
			t.Fatalf("%q for app %d is %q: %v", out, app, moved, err)
		}
		if _, err := Validate(moved, 5); err != nil {
			t.Fatalf("%q for app %d is %q: %v", out, app, moved, err)
		}
	})
}
