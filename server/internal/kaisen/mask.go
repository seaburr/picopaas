package kaisen

import (
	"cmp"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// Hides stored secrets in anything that is shown or logged. Port of app/kaisen/redact.py.

const (
	hidden    = "[REDACTED]"
	leastMask = 6 // shorter values, and shorter encoded forms, would match ordinary text
	clipAt    = 1500
)

// Mask knows the values to hide, and every way that a preview or a tool could spell them.
type Mask struct{ plain, encoded []string }

// NewMask makes a mask for secrets; empty and very short ones can't be hidden.
func NewMask(secrets ...string) *Mask {
	m := &Mask{}
	for _, s := range secrets {
		if utf8.RuneCountInString(s) >= leastMask && !slices.Contains(m.plain, s) {
			m.plain = append(m.plain, s)
		}
	}
	longestFirst(m.plain)
	for _, s := range m.plain {
		m.encoded = append(m.encoded, spellings(s)...)
	}
	return m
}

// Hide replaces the secrets in text.
func (m *Mask) Hide(text string) string {
	for _, s := range m.plain {
		text = strings.ReplaceAll(text, s, hidden)
	}
	for _, s := range m.encoded {
		text = strings.ReplaceAll(text, s, hidden)
	}
	return text
}

func longestFirst(all []string) {
	slices.SortStableFunc(all, func(a, b string) int { return cmp.Compare(utf8.RuneCountInString(b), utf8.RuneCountInString(a)) })
}

// spellings are the encoded forms of a secret, the longest first: base64 at any alignment, hex, escapes, percent-encoding and
// back to front. Splitting it or shifting its letters is out of scope.
func spellings(secret string) []string {
	raw := []byte(secret)
	forms := []string{base64.StdEncoding.EncodeToString(raw), base64.URLEncoding.EncodeToString(raw), hex.EncodeToString(raw), strings.ToUpper(hex.EncodeToString(raw))}
	for lead := range 3 { // what is before the secret in the encoded text moves it by 0, 1 or 2 bytes
		n := lead + len(raw)
		enc := base64.RawStdEncoding.EncodeToString(append(make([]byte, lead), raw...))
		part := enc[[]int{0, 2, 3}[lead] : n/3*4+n%3]
		forms = append(forms, part, strings.NewReplacer("+", "-", "/", "_").Replace(part))
	}
	quoted, _ := pyjson.Marshal(secret, pyjson.Options{ASCII: true}) // a string always works
	var lower, upper strings.Builder
	for _, r := range secret {
		fmt.Fprintf(&lower, `\u%04x`, r)
		fmt.Fprintf(&upper, `\u%04X`, r)
	}
	plus := url.QueryEscape(secret)
	percent := strings.ReplaceAll(plus, "+", "%20")
	back := []rune(secret)
	slices.Reverse(back)
	forms = append(forms, string(quoted[1:len(quoted)-1]), lower.String(), upper.String(), percent, lowerEscapes(percent), plus, string(back))
	slices.Sort(forms)
	forms = slices.DeleteFunc(slices.Compact(forms), func(f string) bool { return f == secret || utf8.RuneCountInString(f) < leastMask })
	longestFirst(forms)
	return forms
}

func lowerEscapes(s string) string {
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' {
			copy(b[i:], strings.ToLower(string(b[i:i+3])))
			i += 2
		}
	}
	return string(b)
}

func clip(s string, n int, more string) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + more
}

// Line is one entry of a run's transcript.
type Line struct{ Role, Text string }

// Transcript flattens a run's stored messages. What the model thought isn't in it.
func (m *Mask) Transcript(messages []any) []Line {
	out := []Line{}
	add := func(role any, text string) {
		out = append(out, Line{Text(role), clip(m.Hide(text), clipAt, " …[truncated]")})
	}
	for _, x := range messages {
		msg, _ := x.(pyjson.Obj)
		if s, ok := get(msg, "content").(string); ok {
			add(get(msg, "role"), s)
			continue
		}
		for _, b := range Blocks(msg) {
			var text string
			switch get(b, "type") {
			case "text":
				text, _ = get(b, "text").(string)
			case "tool_use":
				text = "[call] " + show(get(b, "name")) + " " + dumps(get(b, "input"))
			case "server_tool_use": // what was looked up, never what the pages said
				in, _ := get(b, "input").(pyjson.Obj)
				if text = "[web] read " + show(get(in, "url")); get(b, "name") == "web_search" {
					text = "[web] searched for " + show(get(in, "query"))
				}
			case "tool_result":
				s, ok := get(b, "content").(string)
				if !ok {
					s = dumps(get(b, "content"))
				}
				text = "[result] " + s
			default:
				continue
			}
			add(get(msg, "role"), text)
		}
	}
	return out
}

func get(o pyjson.Obj, k string) any {
	v, _ := o.Get(k)
	return v
}

// Text is a value that should be text, or nothing.
func Text(v any) string {
	s, _ := v.(string)
	return s
}

// show is Python's str() of a stored value.
func show(v any) string {
	switch v := v.(type) {
	case nil:
		return "None"
	case string:
		return v
	case bool:
		return map[bool]string{true: "True", false: "False"}[v]
	}
	return dumps(v)
}

func dumps(v any) string {
	b, err := pyjson.Marshal(v, pyjson.Options{ASCII: true})
	if err != nil { // only numbers that JSON doesn't have, and those can't be stored
		return "null"
	}
	return string(b)
}

// Blocks are the parts of a message that isn't plain text.
func Blocks(msg pyjson.Obj) []pyjson.Obj {
	list, _ := get(msg, "content").([]any)
	var out []pyjson.Obj
	for _, x := range list {
		if b, ok := x.(pyjson.Obj); ok {
			out = append(out, b)
		}
	}
	return out
}

// Clip is the first n characters of a text.
func Clip(s string, n int) string { return clip(s, n, "") }
