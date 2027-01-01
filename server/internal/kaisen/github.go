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
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Commits to GitHub through its Git Data API. Port of app/kaisen/github.py. The token is only ever sent as a header.

// GitHubError says what went wrong in words for people. Code is for the page, Status what GitHub answered, or 0.
type GitHubError struct {
	Text, Code string
	Status     int
	URL        string // the commit, for EditedOutside
}

// EditedOutside is the code of the error for a push that would undo changes that were made outside Kaisen.
const EditedOutside = "edited_outside"

func (e *GitHubError) Error() string { return e.Text }

// Commit is what a push sends. Without a branch it goes to one of Kaisen's own.
type Commit struct {
	Repo, Slug, Branch, Message string
	Files                       []File
	OpenPR                      bool

	Build int64
	Known bool // the build has pushed to this branch before
}

func (c *Commit) target() string {
	if c.Branch == "" {
		return "kaisen/" + c.Slug
	}
	return c.Branch
}

func branchURL(repo, branch string) string { return "https://github.com/" + repo + "/tree/" + branch }

// Every commit of Kaisen's ends with these two lines. Once somebody adds to or changes the commit, they no longer fit its files.
var commitMark = regexp.MustCompile(`(?m)^Kaisen-Build: (\d+)\nKaisen-Tree: (\S+)$`)

func commitMarks(message string) [][]string {
	return commitMark.FindAllStringSubmatch(strings.ReplaceAll(message, "\r\n", "\n"), -1)
}

// isOurs reports whether a commit is one that this build pushed, unchanged. Commits from before the marks have only
// "Kaisen: <name>".
func isOurs(message, tree string, build int64) bool {
	if all := commitMarks(message); len(all) > 0 {
		last := all[len(all)-1]
		return last[1] == strconv.FormatInt(build, 10) && last[2] == tree
	}
	return strings.HasPrefix(message, "Kaisen: ") && !strings.Contains(strings.TrimSpace(message), "\n")
}

func editedOutside(repo, branch, sha string) error {
	return &GitHubError{Text: "The code on the branch " + branch + " was changed outside Kaisen, and Kaisen's next push would undo those changes.",
		Code: EditedOutside, URL: "https://github.com/" + repo + "/commit/" + sha}
}

// Pushed is where it went.
type Pushed struct {
	URL, PR string
	Branch  string
	Seeded  bool     // the repository was empty before
	Skipped []string // files that hold secrets and stayed here
}

// GitHub is where builds are pushed to.
type GitHub interface {
	// CheckRepo says in words that the token can push to the repository.
	CheckRepo(ctx context.Context, token, repo string) (string, error)
	Push(ctx context.Context, token string, c Commit) (*Pushed, error)
	// CheckOutside returns the error EditedOutside if the next push of a build that has pushed before would undo changes.
	CheckOutside(ctx context.Context, token string, c Commit) error
	// FreeBranch is a name for a new branch next to the one a build pushed to.
	FreeBranch(ctx context.Context, token string, c Commit) (string, error)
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
	no := func(code, text string) error { return &GitHubError{Text: text, Code: code, Status: status} }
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
	Message     string               `json:"message"`
}

type object = map[string]any

func (r *repository) do(method, path string, body any) (*reply, error) {
	out := &reply{}
	return out, r.ask(method, path, "", body, out)
}

func (r *repository) ask(method, path, query string, body, into any) error {
	var send io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		send = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(r.ctx, method, r.at+(&url.URL{Path: "/repos/" + r.name + path}).EscapedPath()+query, send)
	if err != nil {
		return err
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
		return unreachable(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubReply))
	if err != nil {
		return unreachable(err)
	}
	if resp.StatusCode >= 400 {
		return explain(resp.StatusCode, raw, resp.Header.Get("X-RateLimit-Remaining"))
	}
	if !json.Valid(raw) {
		return &GitHubError{Text: "GitHub sent a reply Kaisen couldn't read. Try again in a minute.", Code: "bad_reply"}
	}
	return json.Unmarshal(raw, into)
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

// commit is the message of a commit and its files.
func (r *repository) commit(sha string) (message, tree string, err error) {
	tree, err = r.must("GET", "/git/commits/"+sha, nil, func(r *reply) string { message = r.Message; return r.Tree.SHA })
	return message, tree, err
}

// treeUnlessEdited is the files of the commit to build on. It returns EditedOutside if there are changes that a push would undo.
// A branch of somebody's own may have other commits until the build has pushed there: theirs stay.
func (r *repository) treeUnlessEdited(target, sha, base, baseSHA string, build int64, known bool) (string, error) {
	on := sha
	if on == "" {
		on = baseSHA
	}
	message, tree, err := r.commit(on)
	if err != nil {
		return "", err
	}
	mirror := strings.HasPrefix(target, "kaisen/")
	switch {
	case sha != "":
		if (known || mirror) && !isOurs(message, tree, build) {
			return "", editedOutside(r.name, target, sha)
		}
	case known && mirror: // merged and deleted: a new one from here would undo what came after the merge
		var all []struct{ Commit struct{ Message string } }
		if err := r.ask("GET", "/commits", "?"+url.Values{"sha": {base}, "per_page": {"100"}}.Encode(), nil, &all); err != nil {
			return "", err
		}
		for _, c := range all {
			pushed := ""
			for _, m := range commitMarks(c.Commit.Message) {
				if m[1] == strconv.FormatInt(build, 10) {
					pushed = m[2]
				}
			}
			if pushed == tree {
				break
			} else if pushed != "" {
				return "", editedOutside(r.name, base, baseSHA)
			}
		}
	}
	return tree, nil
}

func (at GitHubAPI) CheckOutside(ctx context.Context, token string, c Commit) error {
	r, about, err := at.open(ctx, token, c.Repo)
	if err != nil {
		return err
	}
	base, from := about.base(), ""
	sha, err := r.head(c.target())
	if err == nil && sha == "" {
		from, err = r.head(base)
	}
	if err != nil || sha == "" && from == "" {
		return err
	}
	_, err = r.treeUnlessEdited(c.target(), sha, base, from, c.Build, true)
	return err
}

func (r *reply) base() string {
	if r.Branch == "" {
		return "main"
	}
	return r.Branch
}

// FreeBranch gives a name outside kaisen/ for a branch of somebody's own, because those in it mirror the build.
func (at GitHubAPI) FreeBranch(ctx context.Context, token string, c Commit) (string, error) {
	r := &repository{ctx, string(at), token, c.Repo}
	stem, names := c.target(), []string{}
	if !strings.HasPrefix(stem, "kaisen/") && !strings.HasSuffix(stem, "-kaisen") {
		stem += "-kaisen"
		names = append(names, stem)
	}
	for n := 2; n < 30; n++ {
		names = append(names, fmt.Sprintf("%s-%d", stem, n))
	}
	for _, name := range names {
		if sha, err := r.head(name); err != nil || sha == "" {
			return name, err
		}
	}
	return "", &GitHubError{Text: "There are too many branches of this build already. Delete some on GitHub.", Code: "too_many_branches"}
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
	base := about.base()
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
	branch, sha := c.target(), from
	if branch != base {
		if sha, err = r.head(branch); err != nil {
			return nil, err
		}
	}
	isNew, parent := sha == "", sha
	if isNew {
		parent = from
	}
	old, err := r.treeUnlessEdited(branch, sha, base, from, c.Build, c.Known)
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
	commit, err := r.must("POST", "/git/commits", object{"message": fmt.Sprintf("%s\n\nKaisen-Build: %d\nKaisen-Tree: %s", c.Message, c.Build, made), "tree": made, "parents": []string{parent}}, ownHash)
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
	out.URL, out.Branch = branchURL(c.Repo, branch), branch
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
