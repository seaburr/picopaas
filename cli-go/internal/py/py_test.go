package py

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDecode(t *testing.T) {
	v, err := Decode([]byte(`{"b": 1, "a": [1.50, -0], "b": 2}`))
	if err != nil || JSON(v) != `{"b":2,"a":[1.5,0]}` {
		t.Error(JSON(v), err) // a repeated key keeps its first place and its last value
	}
	for _, bad := range []string{"", "[", "[1]]", "nul", "\"\xff\"", "NaN", strings.Repeat("[", 100000)} {
		if v, err := Decode([]byte(bad)); err == nil {
			t.Errorf("%.20q became %v", bad, v)
		}
	}
	if s := Indented([]any{Float(1e300), []string{"é"}}); s != "[\n  1e+300,\n  [\n    \"\\u00e9\"\n  ]\n]" {
		t.Error(s)
	}
	for text, want := range map[string]string{"1e999": "Infinity", "-1e999": "-Infinity"} {
		if v, err := Decode([]byte(text)); err != nil || JSON(v) != want {
			t.Error(v, err)
		}
	}
	if s := JSON("a\xffb"); utf8.ValidString(s) || Repr("a\xff") != `'a\udcff'` {
		t.Errorf("%q %s", s, Repr("a\xff"))
	}
	if Repr("\U000e0001\u0378") != `'\U000e0001\u0378'` {
		t.Error(Repr("\U000e0001\u0378"))
	}
}

func FuzzDecode(f *testing.F) {
	f.Add([]byte(`{"a": [1, 2.5e3, "\ud83d\ude00", null, true], "a": {}}`))
	f.Add([]byte(`"\ud800"`))
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := Decode(data)
		if err != nil {
			return
		}
		Str(v)
		for _, text := range []string{JSON(v), Indented(v)} {
			if strings.Contains(text, "Infinity") {
				continue
			}
			again, err := Decode([]byte(text))
			if err != nil || !json.Valid([]byte(text)) || !reflect.DeepEqual(v, again) {
				t.Errorf("%q: %q, %v", data, text, err)
			}
		}
	})
}

func FuzzParseTime(f *testing.F) {
	f.Add("2020-01-01T10:11:12.5+05:30")
	f.Add("2020-01-01Z")
	f.Fuzz(func(t *testing.T, s string) {
		if at, ok := ParseTime(s); ok && (at.Year() < 1 || !strings.HasPrefix(s, at.Format("2006-01-02"))) {
			t.Errorf("%q: %v", s, at)
		}
	})
}
