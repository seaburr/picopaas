package kaisen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Commits to GitHub through its Git Data API. Port of app/kaisen/github.py. The token is only ever sent as a header.

// GitHubError says what went wrong in words for people. Code is for the page, Status what GitHub answered, or 0.
type GitHubError struct {
	Text, Code string
	Status     int
}

func (e *GitHubError) Error() string { return e.Text }

// Commit is what a push sends. Without a branch it goes to one of Kaisen's own.
type Commit struct {
	Repo, Slug, Branch, Message string
	Files                       []File
	OpenPR                      bool
}

// Pushed is where it went.
type Pushed struct {
	URL, PR string
	Seeded  bool     // the repository was empty before
	Skipped []string // files that hold secrets and stayed here
}

// GitHub is where builds are pushed to.
type GitHub interface {
	// CheckRepo says in words that the token can push to the repository.
	CheckRepo(ctx context.Context, token, repo string) (string, error)
	Push(ctx context.Context, token string, c Commit) (*Pushed, error)
}

// GitHubAPI is GitHub at an address.
type GitHubAPI string

const (
	gitHubPatience = 30 * time.Second // for one request
	maxGitHubReply = 8 << 20
)

// A redirect isn't followed: the token is for this host only.
var gitHubClient = &http.Client{Timeout: gitHubPatience, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func explain(status int, body []byte, left string) error {
	var said struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &said)
	text := clip(said.Message, 200, "")
	low := strings.ToLower(text)
	has := func(all ...string) bool {
		for _, s := range all {
			if strings.Contains(low, s) {
				return true
			}
		}
		return false
	}
	no := func(code, text string) error { return &GitHubError{text, code, status} }
	switch {
	case status == 401:
		return no("token_invalid", "GitHub rejected the token (401). It may be expired or revoked: make a new token and save it under Output.")
	case status == 429, status == 403 && (left == "0" || has("rate limit", "abuse")):
		return no("rate_limited", "GitHub rate limit reached. Wait a few minutes and press Push again.")
	case status == 403:
		if text != "" {
			text = " (GitHub says: " + text + ")"
		}
		return no("no_permission", "GitHub refused the request (403): the token lacks write access to this repo. A fine-grained token needs Contents: Read and write on it"+text+".")
	case status == 404:
		return no("not_found", "Not found (404): the repo name is wrong, or the token can't see it. For a private repo the token must be granted access to that repo.")
	case status == 409 && has("empty"):
		return no("empty_repo", "The repository is empty and GitHub would not accept the first commit.")
	case (status == 409 || status == 422) && has("fast forward", "fast-forward", "not a fast"):
		return no("non_fast_forward", "The branch changed on GitHub since Kaisen last pushed (not a fast-forward). Use a different branch under Output, or delete that branch on GitHub.")
	case status == 422 && has("protected", "required status"):
		return no("protected_branch", "The branch is protected, so Kaisen can't push to it. Pick a branch name that isn't protected.")
	case status == 413, status == 422 && has("too large"):
		return no("too_large", "GitHub refused a file because it is too large.")
	case status >= 500:
		return no("github_down", fmt.Sprintf("GitHub had a problem (%d). Try again in a minute.", status))
	case text == "":
		text = clip(strings.ToValidUTF8(string(body), "\ufffd"), 200, "")
	}
	return no("github_error", fmt.Sprintf("GitHub error %d: %s", status, text))
}

// repository talks to GitHub about one repository.
type repository struct {
	ctx             context.Context
	at, token, name string
}

// reply holds what is read of any answer.
type reply struct {
	SHA         string               `json:"sha"`
	Object      struct{ SHA string } `json:"object"`
	Tree        struct{ SHA string } `json:"tree"`
	Branch      string               `json:"default_branch"`
	Permissions struct{ Push bool }  `json:"permissions"`
	URL         string               `json:"html_url"`
}

type object = map[string]any

func (r *repository) do(method, path string, body any) (*reply, error) {
	var send io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		send = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(r.ctx, method, r.at+(&url.URL{Path: "/repos/" + r.name + path}).EscapedPath(), send)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "picopaas-kaisen")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	unreachable := func(err error) error {
		var slow net.Error
		if errors.As(err, &slow) && slow.Timeout() {
			return &GitHubError{Text: "GitHub took too long to answer. Try again in a minute.", Code: "timeout"}
		}
		return &GitHubError{Text: "Could not reach GitHub.", Code: "unreachable"}
	}
	resp, err := gitHubClient.Do(req)
	if err != nil {
		return nil, unreachable(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubReply))
	if err != nil {
		return nil, unreachable(err)
	}
	if resp.StatusCode >= 400 {
		return nil, explain(resp.StatusCode, raw, resp.Header.Get("X-RateLimit-Remaining"))
	}
	if !json.Valid(raw) {
		return nil, &GitHubError{Text: "GitHub sent a reply Kaisen couldn't read. Try again in a minute.", Code: "bad_reply"}
	}
	out := &reply{}
	return out, json.Unmarshal(raw, out)
}

// must is do for an answer that has to have the hash which of names.
func (r *repository) must(method, path string, body any, which func(*reply) string) (string, error) {
	out, err := r.do(method, path, body)
	if err != nil {
		return "", err
	}
	if which(out) == "" {
		return "", fmt.Errorf("GitHub's answer to %s %s has no hash", method, path)
	}
	return which(out), nil
}

func ownHash(r *reply) string { return r.SHA }

// head is the newest commit of a branch, or "".
func (r *repository) head(branch string) (string, error) {
	sha, err := r.must("GET", "/git/ref/heads/"+branch, nil, func(r *reply) string { return r.Object.SHA })
	var no *GitHubError
	if errors.As(err, &no) && (no.Status == 404 || no.Status == 409) {
		return "", nil
	}
	return sha, err
}

func (at GitHubAPI) open(ctx context.Context, token, name string) (*repository, *reply, error) {
	if Repo(name) != name || name == "" {
		return nil, nil, &GitHubError{Text: "Repo must look like owner/name", Code: "bad_repo"}
	}
	r := &repository{ctx, string(at), token, name}
	about, err := r.do("GET", "", nil)
	return r, about, err
}

func (at GitHubAPI) CheckRepo(ctx context.Context, token, name string) (string, error) {
	_, about, err := at.open(ctx, token, name)
	if err != nil {
		return "", err
	}
	if !about.Permissions.Push {
		return "", &GitHubError{Text: "Token can read " + name + " but has no push permission", Code: "no_permission"}
	}
	return "OK: can push to " + name, nil
}

func (at GitHubAPI) Push(ctx context.Context, token string, c Commit) (*Pushed, error) {
	r, about, err := at.open(ctx, token, c.Repo)
	if err != nil {
		return nil, err
	}
	base := about.Branch
	if base == "" {
		base = "main"
	}
	out := &Pushed{}
	from, err := r.head(base)
	if err == nil && from == "" { // a repository without a commit takes files only
		if _, err := r.do("PUT", "/contents/README.md", object{"message": "Initial commit", "content": []byte("# Kaisen\n")}); err != nil {
			return nil, err
		}
		out.Seeded = true
		if from, err = r.head(base); err == nil && from == "" {
			return nil, &GitHubError{Text: "Could not initialise the empty repository", Code: "empty_repo"}
		}
	}
	if err != nil {
		return nil, err
	}
	branch := c.Branch
	if branch == "" {
		branch = "kaisen/" + c.Slug
	}
	parent, isNew := from, false
	if branch != base {
		sha, err := r.head(branch)
		if err != nil {
			return nil, err
		}
		if isNew = sha == ""; !isNew {
			parent = sha
		}
	}
	old, err := r.must("GET", "/git/commits/"+parent, nil, func(r *reply) string { return r.Tree.SHA })
	if err != nil {
		return nil, err
	}
	files := make([]object, len(c.Files))
	for i, f := range c.Files {
		sha, err := r.must("POST", "/git/blobs", object{"content": append([]byte{}, f.Data...), "encoding": "base64"}, ownHash)
		if err != nil {
			return nil, err
		}
		files[i] = object{"path": f.Path, "mode": "100644", "type": "blob", "sha": sha}
	}
	tree := object{"tree": files}
	if !strings.HasPrefix(branch, "kaisen/") { // the user's own files stay; a branch of Kaisen's mirrors the build
		tree["base_tree"] = old
	}
	made, err := r.must("POST", "/git/trees", tree, ownHash)
	if err != nil {
		return nil, err
	}
	commit, err := r.must("POST", "/git/commits", object{"message": c.Message, "tree": made, "parents": []string{parent}}, ownHash)
	if err != nil {
		return nil, err
	}
	if isNew {
		_, err = r.do("POST", "/git/refs", object{"ref": "refs/heads/" + branch, "sha": commit})
	} else {
		_, err = r.do("PATCH", "/git/refs/heads/"+branch, object{"sha": commit, "force": false})
	}
	if err != nil {
		return nil, err
	}
	out.URL = "https://github.com/" + c.Repo + "/tree/" + branch
	if c.OpenPR && branch != base {
		pr, err := r.do("POST", "/pulls", object{"title": c.Message, "head": branch, "base": base, "body": "Opened by Kaisen."})
		var no *GitHubError
		if err != nil && !(errors.As(err, &no) && no.Status == 422) { // which means that there is one already
			return nil, err
		}
		if err == nil {
			out.PR = pr.URL
		}
	}
	return out, nil
}
