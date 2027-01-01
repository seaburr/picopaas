package pyjson

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The golden file holds each value beside json.dumps output; the values are read back with our own decoder, so number
// types and key order survive.
func TestMarshalMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/pyjson.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Unmarshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	cases := doc.([]any)
	if len(cases) < 15 {
		t.Fatalf("only %d golden cases", len(cases))
	}
	for _, c := range cases {
		o := c.(Obj)
		v, _ := o.Get("value")
		for name, opt := range map[string]Options{"default": Default, "sorted": Sorted, "compact": ETagged} {
			want, _ := o.Get(name)
			got, err := Marshal(v, opt)
			if err != nil || string(got) != want.(string) {
				t.Errorf("%s: got %s want %s (%v)", name, got, want, err)
			}
		}
		b, _ := Marshal(v, Sorted)
		m := hmac.New(sha256.New, []byte("golden"))
		m.Write(b)
		if want, _ := o.Get("hmac"); hex.EncodeToString(m.Sum(nil)) != want {
			t.Errorf("hmac of %s differs", b)
		}
	}
}

func TestSyntaxErrorsMatchPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/json_errors.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Doc, Msg string
		Pos      int
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		_, err := Unmarshal([]byte(c.Doc))
		var se *SyntaxError
		if !errors.As(err, &se) || se.Msg != c.Msg || se.Pos != c.Pos {
			t.Errorf("%q: got %v, want %s: char %d", c.Doc, err, c.Msg, c.Pos)
		}
	}
}

func TestLimits(t *testing.T) {
	if _, err := Unmarshal([]byte(strings.Repeat("[", 1_000_000))); !errors.Is(err, ErrTooDeep) {
		t.Errorf("deep nesting: %v", err)
	}
	if _, err := Unmarshal([]byte("\"\xff\"")); !errors.Is(err, ErrEncoding) {
		t.Errorf("bad encoding: %v", err)
	}
	if _, err := Marshal(struct{}{}, Default); err == nil {
		t.Error("an unsupported type must be an error, not silent output")
	}
	v, err := Unmarshal([]byte(`{"a":1,"b":2,"a":3}`))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := Marshal(v, Response); string(b) != `{"a":3,"b":2}` {
		t.Errorf("repeated key: %s", b)
	}
}

// The last of a repeated name counts, and an object full of them takes about as long as one without.
func TestRepeatedNames(t *testing.T) {
	const n = 150_000
	var start, other strings.Builder
	for i := range n {
		fmt.Fprintf(&start, `"k%d":1,`, i)
		fmt.Fprintf(&other, `"z%d":1,`, i)
	}
	read := func(rest string) (Obj, time.Duration) {
		doc := []byte("{" + start.String() + rest + `"z":2}`)
		began := time.Now()
		v, err := Unmarshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return v.(Obj), time.Since(began)
	}
	_, usual := read(other.String())
	o, took := read(strings.Repeat(`"z":1,`, n))
	if len(o) != n+1 || o[n] != (KV{"z", int64(2)}) {
		t.Errorf("%d names, the last is %v", len(o), o[len(o)-1])
	}
	if took > 5*usual+time.Second {
		t.Errorf("took %v, without repeated names %v", took, usual)
	}
}
