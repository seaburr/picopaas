package kaisen

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

type goldenRequests struct {
	Requests []struct {
		Role     Role
		Model    string
		Messages json.RawMessage
		Web      *struct {
			Allowed []string `json:"allowed_domains"`
		}
		Guidance string
		Engines  []string
		Want     json.RawMessage
	}
	Rules       []string
	Suggestions [][]json.RawMessage
	Guidance    [][]*string
}

func readRequests(t testing.TB) (g goldenRequests) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/kaisen_requests.json")
	if err != nil {
		t.Fatal(err)
	}
	load(t, raw, &g)
	return g
}

func parsed(t testing.TB, text string) any {
	t.Helper()
	v, err := pyjson.UnmarshalText(text)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func sorted(t testing.TB, v any) string {
	t.Helper()
	b, err := pyjson.Marshal(v, pyjson.Sorted)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRequestsLikePython(t *testing.T) {
	g := readRequests(t)
	cfg := devConfig(t, "1")
	for i, x := range g.Requests {
		messages, _ := parsed(t, string(x.Messages)).([]any)
		before := sorted(t, messages)
		c := Talk{Role: x.Role, Model: x.Model, Effort: "low", Messages: messages, Guidance: x.Guidance}
		if x.Web != nil {
			c.Web, c.Domains = true, x.Web.Allowed
		}
		for _, e := range x.Engines {
			c.Engines.MySQL, c.Engines.Postgres = c.Engines.MySQL || e == "mysql", c.Engines.Postgres || e == "pg"
		}
		got := c.Request(cfg)
		if after := sorted(t, messages); after != before {
			t.Errorf("%d: the history was changed", i)
		}
		want := parsed(t, string(x.Want)).(pyjson.Obj)
		want = append(want, pyjson.KV{K: "output_config", V: pyjson.Obj{{K: "effort", V: "low"}}})
		block := get(want, "system").([]any)[0].(pyjson.Obj)
		block[1].V = g.Rules[get(block, "text").(int64)]
		tools := get(got, "tools").([]any)
		for i := range tools[:len(tools)-1] {
			tools[i] = get(tools[i].(pyjson.Obj), "name")
		}
		if a, b := sorted(t, got), sorted(t, want); a != b {
			n := 0
			for n < min(len(a), len(b)) && a[n] == b[n] {
				n++
			}
			t.Errorf("%d %s: got  …%.200s\nwant …%.200s", i, x.Role, a[max(0, n-40):], b[max(0, n-40):])
		}
	}
}

func TestSuggestionsLikePython(t *testing.T) {
	for _, row := range readRequests(t).Suggestions {
		var text, kept string
		load(t, row[0], &text)
		load(t, row[1], &kept)
		got, found := suggestions(text)
		if want := parsed(t, string(row[2])); got != kept || !reflect.DeepEqual(found, want) {
			t.Errorf("suggestions(%q) = %q %q, want %q %q", text, got, found, kept, want)
		}
	}
}

func TestGuidanceLikePython(t *testing.T) {
	or := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	for _, row := range readRequests(t).Guidance {
		if got := GuidanceOf(or(row[0]), or(row[1])); got != *row[2] {
			t.Errorf("GuidanceOf(%q, %q) = %q, want %q", or(row[0]), or(row[1]), got, *row[2])
		}
	}
}

// Every placeholder has to be filled in, whatever the platform has.
func TestRulesAreComplete(t *testing.T) {
	cfg := devConfig(t, "1")
	for role := range toolsFor {
		for i := range 8 {
			c := Talk{Role: role, Model: DefaultModel, Messages: []any{user("x")}, Web: i&1 > 0, Engines: Engines{i&2 > 0, i&4 > 0}}
			if text := sorted(t, get(c.Request(cfg), "system")); strings.Contains(text, "{{") {
				t.Errorf("%s %d: %s", role, i, text[strings.Index(text, "{{"):][:60])
			}
		}
	}
}
