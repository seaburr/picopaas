package pyval

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

func TestEmailMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/emails.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ In, Out, Error string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 40 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		got, err := Email(c.In)
		msg := ""
		if err != nil {
			got, msg = "", "value is not a valid email address: "+err.Error()
		}
		if got != c.Out || msg != c.Error {
			t.Errorf("%.50q:\n got  %q %q\n want %q %q", c.In, got, msg, c.Out, c.Error)
		}
	}
}

func TestPathInt(t *testing.T) {
	for raw, want := range map[string]int64{"7": 7, "+7": 7, "-7": -7, " 7 ": 7, "1_000": 1000, "5.0": 5, "99999999999999999999": -1} {
		if n, err := PathInt("id", raw); err != nil || n != want {
			t.Errorf("%q = %d, %v", raw, n, err)
		}
	}
	for _, raw := range []string{"", "x", "1.5", "1__0", "_1", "--1", "0x1", "1e3"} {
		if _, err := PathInt("id", raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}

func TestStringRules(t *testing.T) {
	if Strip("\x1c x\u00a0") != "x" || Printable("a\u200bb") || !Printable("é b") || !Timezone("America/New_York") || Timezone("Mars") || Timezone("") {
		t.Error("a string rule differs from Python")
	}
	if !strings.Contains(timezones, "UTC") {
		t.Error("the timezone list is empty")
	}
}

// pydantic's lax bool rules.
func TestBool(t *testing.T) {
	for doc, want := range map[string]string{`true`: "true", `1`: "true", `1.0`: "true", `"YES"`: "true", `0`: "false", `0.0`: "false", `"off"`: "false",
		`2`: "bool_parsing", `2.0`: "bool_parsing", `"maybe"`: "bool_parsing", `1.5`: "bool_type", `[]`: "bool_type", `null`: "bool_type"} {
		m, err := Body(mustJSON(t, `{"b":`+doc+`}`), true)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := m.Bool("b", true, false)
		got := strconv.FormatBool(b)
		if errs, ok := m.Done().(Errors); ok {
			got = errs[0].Type
		}
		if got != want {
			t.Errorf("%s = %s, want %s", doc, got, want)
		}
	}
	m, _ := Body(mustJSON(t, `{"b":null}`), true)
	if _, ok := m.Bool("b", false, true); ok || m.Done() != nil {
		t.Error("a nullable null")
	}
}

func TestJoin(t *testing.T) {
	a, other := Errors{{Type: "a"}}, errors.New("x")
	if Join(nil, nil) != nil || len(Join(a, nil, a).(Errors)) != 2 || Join(a, other) != other {
		t.Error("Join")
	}
}

func mustJSON(t *testing.T, s string) any {
	t.Helper()
	v, err := pyjson.Unmarshal([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestPositive: pydantic words "more than 0" in another way than a minimum.
func TestPositive(t *testing.T) {
	for raw, want := range map[string]string{"n=1": "", "n=0": "Input should be greater than 0", "n=-5": "Input should be greater than 0", "n=101": "Input should be less than or equal to 100"} {
		m := Query(raw)
		n, ok := m.Int("n", true, false, Positive, 100)
		said := ""
		if errs, _ := m.Done().(Errors); len(errs) == 1 {
			said = fmt.Sprint(errs.Detail()[0])
		}
		if ok != (want == "") || ok && n != 1 || !strings.Contains(said, want) {
			t.Errorf("%s: %d, %v, %s", raw, n, ok, said)
		}
	}
}
