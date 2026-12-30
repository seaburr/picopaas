package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestLinesMatchPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/redacted.json")
	if err != nil {
		t.Fatal(err)
	}
	var d struct{ Pieces, Cases, Sums []string }
	if err := json.Unmarshal(raw, &d); err != nil || len(d.Cases) < 3000 || len(d.Cases) != len(d.Sums) {
		t.Fatal(len(d.Cases), len(d.Sums), err)
	}
	masked := 0
	for i, c := range d.Cases {
		line := ""
		for n := range strings.FieldsSeq(c) {
			k, _ := strconv.Atoi(n)
			line += d.Pieces[k]
		}
		out := Line(line)
		if sum := sha256.Sum256([]byte(out)); hex.EncodeToString(sum[:4]) != d.Sums[i] {
			t.Errorf("%s: %q becomes %q, which isn't what Python makes of it", c, line, out)
		}
		if out != line {
			masked++
		}
	}
	if masked < len(d.Cases)/3 {
		t.Error("only", masked, "lines had a secret")
	}
}

// FuzzLine: nothing panics, and a key stays masked whatever is around it.
func FuzzLine(f *testing.F) {
	f.Add("GET /x?token=", " 200")
	f.Add("Authorization: Bearer ", "\"")
	f.Add("\xff", "\x00")
	key := "pp_" + "sk_" + strings.Repeat("0123456789abcdef", 4)
	f.Fuzz(func(t *testing.T, before, after string) {
		if out := Line(before + key + after); strings.Contains(out, key) {
			t.Fatalf("%q", out)
		}
	})
}
