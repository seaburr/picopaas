package pyjson

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"
)

func TestMarshalTypes(t *testing.T) {
	big1, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	for _, c := range []struct {
		v    any
		o    Options
		want string
	}{
		{map[string]any{"b": 1, "a": []string{"x"}}, Response, `{"a":["x"],"b":1}`}, // a Go map is always sorted
		{[]Obj{{{"k", int64(2)}}, {}}, Response, `[{"k":2},{}]`},
		{json.Number("1.50"), Response, "1.50"},
		{big1, Response, big1.String()},
		{[]any{math.NaN(), math.Inf(1), math.Inf(-1)}, Default, "[NaN, Infinity, -Infinity]"}, // json.dumps' allow_nan
	} {
		if got, err := Marshal(c.v, c.o); err != nil || string(got) != c.want {
			t.Errorf("%v: %s, %v", c.v, got, err)
		}
	}
	for _, v := range []any{math.NaN(), math.Inf(-1), []any{math.Inf(1)}, Obj{{"k", math.NaN()}}, struct{}{}, []any{struct{}{}}} {
		if got, err := Marshal(v, Response); err == nil {
			t.Errorf("%v became %s", v, got)
		}
	}
}

func TestUnmarshalLimits(t *testing.T) {
	nest := func(n int) []byte { return []byte(strings.Repeat("[", n) + strings.Repeat("]", n)) }
	if _, err := Unmarshal(nest(100)); err != nil {
		t.Error(err)
	}
	for name, c := range map[string]struct {
		doc  []byte
		want error
	}{
		"100,000 brackets":         {nest(100000), ErrTooDeep},
		"objects too":              {[]byte(strings.Repeat(`{"a":`, 100000)), ErrTooDeep},
		"a 5,000-digit integer":    {[]byte(strings.Repeat("9", 5000)), ErrTooDeep},
		"bytes that aren't UTF-8":  {[]byte("\"\xff\""), ErrEncoding},
		"half a surrogate pair":    {[]byte(`"\ud800"`), ErrEncoding},
		"in a key, and a list too": {[]byte(`[{"\uDC00":1}]`), ErrEncoding},
	} {
		if _, err := Unmarshal(c.doc); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	v, err := Unmarshal([]byte(`{"a":1,"b":[NaN,Infinity,-Infinity,"\u00E9\uABCD"],"a":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := Marshal(v, Options{Compact: true}); string(b) != `{"a":2,"b":[NaN,Infinity,-Infinity,"é`+"\uabcd"+`"]}` {
		t.Errorf("%s", b) // a repeated key keeps its first place and its last value
	}
	var o Obj
	o.set("x", 1)
	o.set("x", 2)
	if len(o) != 1 || o[0].V != 2 {
		t.Error(o)
	}
	if _, err = Unmarshal([]byte("[")); err == nil || !strings.Contains(err.Error(), "char 1") {
		t.Error(err)
	}
}
