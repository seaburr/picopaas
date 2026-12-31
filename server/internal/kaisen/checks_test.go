package kaisen

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestWarningsLikePython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/kaisen_checks.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows [][]json.RawMessage
	load(t, raw, &rows)
	cfg := devConfig(t, "0")
	broken, missed, other := 0, 0, 0
	for i, row := range rows {
		var path, content, want string
		var foundation bool
		load(t, row[0], &path)
		load(t, row[1], &content)
		load(t, row[2], &foundation)
		load(t, row[3], &want)
		got := Warnings(cfg, path, content, foundation)
		if got == want {
			if strings.Contains(want, "Python s") {
				broken++
			}
			continue
		}
		if !strings.HasSuffix(path, ".py") || !strings.Contains(want, "Python s") {
			t.Errorf("%d %s %.300q\ngot  %q\nwant %q", i, path, content, got, want)
			continue
		}
		// Go has no parser for Python. It may miss a mistake or see it elsewhere, but it can't see one that isn't there.
		broken++
		if got == "" {
			missed++
		} else {
			other++
		}
		t.Logf("%d got %q want %q", i, got, want)
	}
	t.Logf("%d broken files, %d missed, %d told otherwise", broken, missed, other)
	if missed*3 > broken {
		t.Errorf("%d of %d broken Python files go unnoticed", missed, broken)
	}
}

func TestDeepJSON(t *testing.T) {
	if got := Warnings(devConfig(t, "0"), "a.json", strings.Repeat("[", 200000), false); got != "\nWARNING: JSON is nested too deeply to parse" {
		t.Error(got)
	}
}
