package kaisen

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func readText(t testing.TB) (g struct{ Scans, Masks, Paths [][]json.RawMessage }) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/kaisen_text.json")
	if err == nil {
		err = json.Unmarshal(raw, &g)
	}
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func scan(t testing.TB, row []json.RawMessage, into ...any) {
	t.Helper()
	for i, v := range into {
		if err := json.Unmarshal(row[i], v); err != nil {
			t.Fatalf("%s: %v", row[i], err)
		}
	}
}

func unveil(t testing.TB, s string) string {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	for i := range b {
		b[i] ^= 0x5A
	}
	return string(b)
}

func TestScanMatchesPython(t *testing.T) {
	found := map[string]int{}
	for _, row := range readText(t).Scans {
		var veiled string
		var want [3][]any
		scan(t, row, &veiled, &want[0], &want[1], &want[2])
		text := unveil(t, veiled)
		for i, hit := range []*Hit{Scan(text, false), Scan(text, true), ScanToken(text)} {
			var got []any
			if hit != nil {
				got = []any{hit.Kind, float64(hit.Line)}
				found[hit.Kind]++
			}
			if !reflect.DeepEqual(got, want[i]) {
				t.Errorf("%s of %q: %v, want %v", []string{"document", "code", "chat"}[i], text, got, want[i])
			}
		}
	}
	if len(found) < 40 {
		t.Error("only", len(found), "kinds were found")
	}
}

func TestMaskMatchesPython(t *testing.T) {
	changed := 0
	for _, row := range readText(t).Masks {
		var secrets []string
		var text, want string
		scan(t, row, &secrets, &text, &want)
		if got := NewMask(secrets...).Hide(text); got != want {
			t.Errorf("%q without %q: %q, want %q", text, secrets, got, want)
		}
		if text != want {
			changed++
		}
	}
	if changed < 250 {
		t.Error("only", changed, "texts held a secret")
	}
}

func TestPathsMatchPython(t *testing.T) {
	for _, row := range readText(t).Paths {
		var name string
		var clean, write map[string]*string
		var upload, foundation bool
		var shadow *string
		scan(t, row, &name, &clean, &upload, &write, &foundation, &shadow)
		if shadow == nil {
			shadow = new(string)
		}
		tell := func(s string, err error) map[string]*string {
			if err != nil {
				s = err.Error()
				return map[string]*string{"error": &s}
			}
			return map[string]*string{"ok": &s}
		}
		if got := tell(CleanPath(name)); !reflect.DeepEqual(got, clean) {
			t.Errorf("%q becomes %v, want %s", name, got, row[1])
		}
		if got := OfUploads(name); got != upload {
			t.Errorf("%q belongs to uploads: %v", name, got)
		}
		if got := OfFoundation(name); got != foundation {
			t.Errorf("%q belongs to the foundation: %v", name, got)
		}
		if got := shadowProblem(name); got != *shadow {
			t.Errorf("%q: %q, want %q", name, got, *shadow)
		}
		if got := MayWrite(name); (got != nil) != (write["error"] != nil) || got != nil && got.Error() != *write["error"] {
			t.Errorf("writing %q: %v, want %s", name, got, row[3])
		}
	}
}
