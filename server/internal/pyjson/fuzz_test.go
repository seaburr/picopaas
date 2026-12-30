package pyjson

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"unicode/utf8"
)

// FuzzUnmarshal: no input panics, valid JSON is accepted, and what was read survives being written and read again.
func FuzzUnmarshal(f *testing.F) {
	for _, s := range []string{`{"a":[1,2.5,-0,1e400,null,true,"é\ud83d\ude00\n"]}`, `[[[[]]]]`, `"\ud800"`, `NaN`, `-Infinity`, `{"a":1,"a":2}`, "\xef\xbb\xbf{}", `1_0`, `'x'`, `{`, `"' OR 1=1 --"`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, doc []byte) {
		v, err := Unmarshal(doc)
		if err != nil {
			if utf8.Valid(doc) && json.Valid(doc) && len(doc) < 1000 && !errors.Is(err, ErrEncoding) { // longer ones can hit Python's own limits
				t.Fatalf("%q is valid JSON but was refused: %v", doc, err)
			}
			return
		}
		out, err := Marshal(v, Default)
		if err != nil {
			t.Fatalf("%q was read but can't be written: %v", doc, err)
		}
		again, err := Unmarshal(out)
		if err != nil {
			t.Fatalf("%q was written as %q, which can't be read: %v", doc, out, err)
		}
		if second, err := Marshal(again, Default); err != nil || string(second) != string(out) {
			t.Fatalf("%q isn't stable: %q then %q, %v (%v)", doc, out, second, err, reflect.TypeOf(v))
		}
	})
}
