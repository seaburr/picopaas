package kaisen

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// whole gives the files that are the library's their text back.
func whole(files map[string]*string) map[string]string {
	out := map[string]string{}
	for p, text := range files {
		if text == nil {
			v, _ := pyjson.Obj(library.files).Get(p)
			s := v.(string)
			text = &s
		}
		out[p] = *text
	}
	return out
}

func apply(files map[string]string, changes []Change) map[string]string {
	out := maps.Clone(files)
	for _, c := range changes {
		if delete(out, c.Path); !c.Delete {
			out[c.Path] = c.Text
		}
	}
	return out
}

func TestFoundationMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/kaisen_foundation.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Parsed, Laid, Problems [][]json.RawMessage
		Lock, Notice           string
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if LockHash(library.version) != g.Lock || Notice("my-app") != g.Notice {
		t.Error("the lock file or the notice differs")
	}
	for _, row := range g.Parsed {
		var text, state string
		var problems []string
		var asked bool
		scan(t, row[:2], &text, &state)
		scan(t, row[3:], &problems, &asked)
		f := ParseFoundation(text)
		if got := map[[2]bool]string{{true, false}: "on", {false, true}: "invalid", {}: "off"}[[2]bool{f.On, f.Invalid}]; got != state {
			t.Errorf("%.80q is %s, want %s", text, got, state)
		}
		if f.On {
			cfg := dumps(pyjson.Obj{{K: "version", V: f.Version}, {K: "signup", V: f.Signup}, {K: "roles", V: f.Roles}, {K: "admin", V: f.Admin}, {K: "telemetry", V: f.Telemetry}})
			var got, want any
			if json.Unmarshal([]byte(cfg), &got) != nil || json.Unmarshal(row[2], &want) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%.80q: %s, want %s", text, cfg, row[2])
			}
		}
		m, err := manifest(text)
		if got := foundationProblems(m); err == nil && !slices.Equal(got, problems) {
			t.Errorf("%.120q: %q, want %q", text, got, problems)
		}
		if asks(text) != asked {
			t.Errorf("%.80q asks for the foundation: %v", text, !asked)
		}
	}
	for _, row := range g.Problems {
		var text string
		var want []string
		if scan(t, row, &text, &want); !slices.Equal(RequirementProblems(text), want) {
			t.Errorf("%q: %q, want %q", text, RequirementProblems(text), want)
		}
	}
	kept := 0
	for i, row := range g.Laid {
		var before, after, admitted map[string]*string
		var floor, had int64
		var notes []string
		var keep bool
		scan(t, row, &before, &floor, &after, &notes, &keep, &had, &admitted)
		files := whole(before)
		l := Lay(files, floor)
		if got := apply(files, l.Changes); !maps.Equal(got, whole(after)) {
			t.Errorf("case %d leaves %q, want %q", i, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(after)))
			t.Logf("%q, want %q", got[required], whole(after)[required])
		}
		if !slices.Equal(l.Notes, notes) || l.Keep != keep {
			t.Errorf("case %d: %q %v, want %q %v", i, l.Notes, l.Keep, notes, keep)
		}
		if got := LaidVersion(files[lockPath]); got != had {
			t.Errorf("case %d had version %d, want %d", i, got, had)
		}
		if got := Admit(files); !maps.Equal(got, whole(admitted)) {
			t.Errorf("case %d admits %q", i, slices.Sorted(maps.Keys(got)))
		}
		if again := Lay(apply(files, l.Changes), 0); again.Changes != nil && !l.Keep {
			t.Errorf("case %d isn't settled: %d more changes", i, len(again.Changes))
		}
		if keep {
			kept++
		}
	}
	if kept < 50 {
		t.Error("only", kept, "cases lost files of the builder's own")
	}
}
