package servicetest

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/seaburr/picopaas/server/internal/kaisen"
)

// Outside answers as GitHub does under /github and as the model's API does under /model, for the real clients of both. What a
// repository is called and what a brief says decide how: see github and model. It notes what it was asked, in a common form.
type Outside struct {
	mu    sync.Mutex
	asked []map[string]any
	refs  map[string]string // the newest commit, by repository and branch
	turns map[string]int    // how often a repository, or a brief, was asked for
	made  map[string]commit // by repository and hash
}

type commit struct{ message, tree, parent string }

// NewOutside has no commits yet.
func NewOutside() *Outside {
	return &Outside{refs: map[string]string{}, turns: map[string]int{}, made: map[string]commit{}}
}

// Asked returns the requests since the last call.
func (o *Outside) Asked() []map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := o.asked
	o.asked = nil
	return out
}

func (o *Outside) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	note := map[string]any{"method": r.Method, "path": r.URL.Path, "body": body}
	o.asked = append(o.asked, note)
	w.Header().Set("Content-Type", "application/json")
	if path, ok := strings.CutPrefix(r.URL.Path, "/github/repos/"); ok {
		note["token"], note["accept"] = r.Header.Get("Authorization"), r.Header.Get("Accept")
		o.github(w, r.Method, path, body)
		return
	}
	key, bearer := r.Header.Get("X-Api-Key"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if key != "" && bearer != "" {
		key, bearer = "two keys", ""
	}
	key += bearer // the libraries send it in one or the other
	note["key"] = key
	if id, ok := strings.CutPrefix(r.URL.Path, "/model/v1/models/"); ok {
		o.key(w, key, id)
		return
	}
	// one library sends texts as strings, the other as blocks
	body["system"] = blocks(body["system"])
	said := ""
	list, _ := body["messages"].([]any)
	for _, m := range list {
		if m, ok := m.(map[string]any); ok {
			m["content"] = blocks(m["content"])
			for _, b := range m["content"].([]any) {
				if b, ok := b.(map[string]any); ok {
					said += fmt.Sprint(b["text"])
				}
			}
		}
	}
	o.model(w, said)
}

func blocks(v any) any {
	if s, ok := v.(string); ok {
		return []any{map[string]any{"type": "text", "text": s}}
	}
	if v == nil {
		return []any{}
	}
	return v
}

func answer(w http.ResponseWriter, status int, body any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (o *Outside) github(w http.ResponseWriter, method, path string, body map[string]any) {
	owner, rest, _ := strings.Cut(path, "/")
	name, rest, _ := strings.Cut(rest, "/")
	repo := owner + "/" + name
	no := func(status int, text string) { answer(w, status, map[string]any{"message": text}) }
	sha := func(kind string) string {
		o.turns[repo]++
		return fmt.Sprintf("%s-%d", kind, o.turns[repo])
	}
	if o.refs[repo+" main"] == "" && name != "empty" && name != "stuck" {
		o.refs[repo+" main"] = "commit-0"
	}
	switch name {
	case "gone":
		no(404, "Not Found")
		return
	case "expired":
		no(401, "Bad credentials")
		return
	case "busy":
		w.Header().Set("X-RateLimit-Remaining", "0")
		no(403, "API rate limit exceeded")
		return
	case "down":
		w.WriteHeader(502)
		return
	case "garbage":
		_, _ = w.Write([]byte("<html>"))
		return
	case "hangup":
		panic(http.ErrAbortHandler)
	}
	change := func(branch, message string) { // by somebody else
		o.made[repo+" theirs-"+branch] = commit{message, "tree-theirs", o.refs[repo+" "+branch]}
		o.refs[repo+" "+branch] = "theirs-" + branch
	}
	branch, isRef := strings.CutPrefix(rest, "git/ref/heads/")
	moved, isMove := strings.CutPrefix(rest, "git/refs/heads/")
	switch {
	case rest == "":
		answer(w, 200, map[string]any{"default_branch": "main", "permissions": map[string]any{"push": name != "readonly"}})
	case isRef:
		if at := o.refs[repo+" "+branch]; at != "" {
			answer(w, 200, map[string]any{"object": map[string]any{"sha": at}})
		} else if o.refs[repo+" main"] == "" {
			no(409, "Git Repository is empty.")
		} else {
			no(404, "Not Found")
		}
	case rest == "contents/README.md":
		if name != "stuck" {
			o.refs[repo+" main"] = "commit-0"
		}
		answer(w, 201, map[string]any{})
	case strings.HasPrefix(rest, "git/commits/"):
		c := o.made[repo+" "+strings.TrimPrefix(rest, "git/commits/")]
		if c.tree == "" {
			c = commit{"Initial commit", "tree-0", ""}
		}
		answer(w, 200, map[string]any{"message": c.message, "tree": map[string]any{"sha": c.tree}})
	case rest == "commits":
		list := []any{}
		for at := o.refs[repo+" main"]; at != "" && name != "forgets"; at = o.made[repo+" "+at].parent {
			list = append(list, map[string]any{"sha": at, "commit": map[string]any{"message": o.made[repo+" "+at].message}})
		}
		answer(w, 200, list)
	case rest == "git/blobs" && name == "large":
		no(422, "Sorry, your input was too large to process.")
	case rest == "git/blobs" && name == "refused":
		no(403, "Resource not accessible by personal access token")
	case rest == "git/blobs": // named by its content, as in git, so the order of the files doesn't matter
		answer(w, 201, map[string]any{"sha": fmt.Sprintf("blob-%.12x", sha256.Sum256([]byte(fmt.Sprint(body["content"]))))})
	case rest == "git/trees":
		answer(w, 201, map[string]any{"sha": sha("trees")})
	case rest == "git/commits":
		at, parent := sha("commits"), ""
		if all, _ := body["parents"].([]any); len(all) > 0 {
			parent = fmt.Sprint(all[0])
		}
		o.made[repo+" "+at] = commit{fmt.Sprint(body["message"]), fmt.Sprint(body["tree"]), parent}
		answer(w, 201, map[string]any{"sha": at})
	case rest == "git/refs" && name == "protected":
		no(422, "Cannot create ref due to branch protected rules")
	case isMove && name == "diverged":
		no(422, "Update is not a fast forward")
	case rest == "git/refs":
		at, on := strings.TrimPrefix(fmt.Sprint(body["ref"]), "refs/heads/"), fmt.Sprint(body["sha"])
		o.refs[repo+" "+at] = on
		answer(w, 201, map[string]any{})
		// what people do once the first branch is there
		first := o.turns[repo+" branches"] == 0
		o.turns[repo+" branches"]++
		switch {
		case !first:
		case name == "edited":
			change(at, "Fix a typo")
		case name == "merged", name == "merged-edited": // squashed, and the branch is gone
			c := o.made[repo+" "+on]
			o.made[repo+" squashed"] = commit{"Kaisen (#1)\n\n* " + c.message, c.tree, "commit-0"}
			o.refs[repo+" main"] = "squashed"
			delete(o.refs, repo+" "+at)
			if name == "merged-edited" {
				change("main", "Fix a typo")
			}
		}
	case isMove:
		o.refs[repo+" "+moved] = fmt.Sprint(body["sha"])
		answer(w, 200, map[string]any{})
		if key := repo + " moves of main"; name == "edited" && moved == "main" && o.turns[key] == 0 {
			o.turns[key]++
			change(moved, "Merge a typo")
		}
	case rest == "pulls":
		key := repo + " pull " + fmt.Sprint(body["head"])
		if o.refs[key] != "" {
			no(422, "A pull request already exists")
			return
		}
		o.refs[key] = "1"
		answer(w, 201, map[string]any{"html_url": "https://github.com/" + repo + "/pull/1"})
	default:
		no(500, "the stand-in doesn't know "+method+" "+rest)
	}
}

func modelError(w http.ResponseWriter, status int, kind, text string) {
	answer(w, status, map[string]any{"type": "error", "error": map[string]any{"type": kind, "message": text}, "request_id": "req_1"})
}

// key says no to keys that end in a status.
func (o *Outside) key(w http.ResponseWriter, key, model string) {
	switch {
	case strings.HasSuffix(key, "-401"):
		modelError(w, 401, "authentication_error", "invalid x-api-key")
	case strings.HasSuffix(key, "-404"):
		modelError(w, 404, "not_found_error", "model: "+model)
	default:
		answer(w, 200, map[string]any{"type": "model", "id": model, "display_name": model, "created_at": "2026-01-01T00:00:00Z", "max_input_tokens": 1000000, "max_tokens": 128000})
	}
}

var (
	order  = regexp.MustCompile(`fail (\d+)( once)?`)
	halves = regexp.MustCompile(`(?s)^(.*?)(.{0,9})$`)
)

// model repeats the brief, unless that asks for something else: "fail 529", "fail 429 once", "no words", "a secret", "overloaded"
// for an error in the middle of the answer, or "hang up" for none at all.
func (o *Outside) model(w http.ResponseWriter, said string) {
	_, brief, _ := strings.Cut(said, "<brief>\n")
	brief, _, _ = strings.Cut(brief, "\n</brief>")
	o.turns[brief]++
	if m := order.FindStringSubmatch(brief); m != nil && (m[2] == "" || o.turns[brief]%2 == 1) {
		status, _ := strconv.Atoi(m[1])
		text := "no, for a test"
		if strings.Contains(brief, "credit") {
			text = "Your credit balance is too low to access the Anthropic API."
		}
		modelError(w, status, map[int]string{429: "rate_limit_error", 529: "overloaded_error", 500: "api_error", 401: "authentication_error"}[status], text)
		return
	}
	text := "Better: " + brief
	if strings.Contains(brief, "a secret") {
		text += " sk-" + "ant-api03-" + strings.Repeat("Ab1", 12)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(kind string, more map[string]any) {
		more["type"] = kind
		b, _ := json.Marshal(more)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
		w.(http.Flusher).Flush()
	}
	send("message_start", map[string]any{"message": map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": kaisen.DefaultModel, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 700 + len(brief), "cache_creation_input_tokens": 30, "cache_read_input_tokens": 20, "output_tokens": 1}}})
	send("ping", map[string]any{})
	block := func(i int, start map[string]any, deltas ...map[string]any) {
		send("content_block_start", map[string]any{"index": i, "content_block": start})
		for _, d := range deltas {
			send("content_block_delta", map[string]any{"index": i, "delta": d})
		}
		send("content_block_stop", map[string]any{"index": i})
	}
	block(0, map[string]any{"type": "thinking", "thinking": "", "signature": ""}, map[string]any{"type": "signature_delta", "signature": "c2ln"})
	switch {
	case strings.Contains(brief, "overloaded"):
		send("error", map[string]any{"error": map[string]any{"type": "overloaded_error", "message": "Overloaded"}})
		return
	case strings.Contains(brief, "hang up"):
		panic(http.ErrAbortHandler)
	case !strings.Contains(brief, "no words"):
		m := halves.FindStringSubmatch(text)
		block(1, map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": m[1]}, map[string]any{"type": "text_delta", "text": m[2]})
	}
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 40 + len(text)}})
	send("message_stop", map[string]any{})
}
