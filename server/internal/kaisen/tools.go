package kaisen

import (
	_ "embed"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// What the model can do, and how old results get shorter. Port of the tool half of app/kaisen/llm.py.

//go:embed tools.json
var toolsJSON string

// toolsFor are the tools of each role. A role can only use what is in its list, whatever the model asks for.
var toolsFor = func() map[Role][]any {
	v, err := pyjson.UnmarshalText(toolsJSON)
	if err != nil {
		panic(err)
	}
	out := map[Role][]any{}
	for _, kv := range v.(pyjson.Obj) {
		out[Role(kv.K)] = kv.V.([]any)
	}
	return out
}()

func (r Role) may(tool string) bool {
	return slices.ContainsFunc(toolsFor[r], func(t any) bool { return get(t.(pyjson.Obj), "name") == tool })
}

const (
	keepTurns  = 8   // the results of so many of the model's latest turns are always sent whole
	turnStride = 8   // and the older ones get shorter in groups of turns, or the cache would never fit
	shortBytes = 200 // results that aren't longer stay as they are
)

// elide shortens what old tool calls returned to a note about them, and reports whether it did. An answer from a person stays.
func elide(messages []any) (out []any, shorter bool) {
	var turns []int
	for i, x := range messages {
		if m, _ := x.(pyjson.Obj); get(m, "role") == "assistant" {
			turns = append(turns, i)
		}
	}
	old := max(0, len(turns)-keepTurns) / turnStride * turnStride
	if old == 0 {
		return messages, false
	}
	calls := map[string]pyjson.Obj{}
	for i, x := range messages {
		m, _ := x.(pyjson.Obj)
		if blocks, ok := get(m, "content").([]any); ok && get(m, "role") == "user" && i < turns[old] {
			shorter = true
			blocks = slices.Clone(blocks)
			for j, x := range blocks {
				b, _ := x.(pyjson.Obj)
				call := calls[dumps(get(b, "tool_use_id"))]
				if size := resultSize(get(b, "content")); get(b, "type") == "tool_result" && get(call, "name") != "ask_human" && size > shortBytes {
					blocks[j] = with(b, "content", stub(call, size))
				}
			}
			x = with(m, "content", blocks)
		} else if get(m, "role") == "assistant" {
			for _, b := range Blocks(m) {
				if get(b, "type") == "tool_use" {
					calls[dumps(get(b, "id"))] = b
				}
			}
		}
		out = append(out, x)
	}
	return out, shorter
}

func resultSize(content any) int {
	if s, ok := content.(string); ok {
		return len(s)
	}
	return len(dumps(content))
}

func stub(call pyjson.Obj, size int) string {
	what := "tool"
	if call != nil {
		what = show(get(call, "name"))
		in, _ := get(call, "input").(pyjson.Obj)
		arg := get(in, "path")
		if !truthy(arg) {
			arg = get(in, "pattern")
		}
		if truthy(arg) {
			what += " " + show(arg)
		}
	}
	long := fmt.Sprintf("%d B", size)
	if size >= 1024 {
		long = fmt.Sprintf("%.1f KB", float64(size)/1024)
	}
	return "[old tool result elided: " + what + ", " + long + "]"
}

var suggestion = regexp.MustCompile(`(?i)^[ \t>*\-]*next` + sp + `*:` + sp + `*(.+?)` + sp + `*$`)

// suggestions takes the lines that start with "Next:" out of a summary.
func suggestions(summary string) (string, []any) {
	var kept []string
	found := []any{}
	for _, line := range bareLines(summary) {
		m := suggestion.FindStringSubmatch(line)
		if m == nil {
			kept = append(kept, line)
			continue
		}
		if text := strings.Trim(clean(m[1]), "*_ "); text != "" && !slices.Contains(found, any(text)) {
			found = append(found, clip(text, maxSuggestion, ""))
		}
	}
	return clean(strings.Join(kept, "\n")), found[:min(len(found), maxSuggested)]
}
