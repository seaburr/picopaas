package httpapi

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

const pushHere = "/kaisen/builds/1/push"

// asked returns the paths of the requests to GitHub or the model since the last call.
func (c *client) asked() (out []string) {
	for _, q := range c.outside.Asked() {
		out = append(out, q["method"].(string)+" "+q["path"].(string))
	}
	return out
}

func TestPushSendsNoSecrets(t *testing.T) {
	c, two, _ := builders(t, nil)
	c.exec("UPDATE kaisen_files SET content = 'The word is not-the-password.' WHERE path = 'index.html'")
	c.exec("INSERT INTO kaisen_files (build_id, path, content, size) VALUES (1, '.env', 'A=1', 3)")
	w := c.want(202, c.do("POST", pushHere, "", "Cookie", two))
	if s := w.Body.String(); !strings.Contains(s, `"status":"done"`) || !strings.Contains(s, "Not pushed because they look like secrets: .env") {
		t.Errorf("%s", s)
	}
	sent, _ := json.Marshal(c.outside.Asked())
	for _, no := range []string{"bm90LXRoZS1wYXNzd29yZA", ".env", "cmVmZXJlbmNl", "references/"} { // not-the-password in base64, and what only the model reads
		if strings.Contains(string(sent), no) {
			t.Errorf("%s was sent", no)
		}
	}
	if !strings.Contains(string(sent), "uploads/a.png") || strings.Count(string(sent), "Bearer not-a-github-token") < 5 {
		t.Errorf("%s", sent)
	}
	if audit := c.text("SELECT detail FROM audit_log WHERE action = 'kaisen.push'"); !strings.HasPrefix(audit, "repo=me/app push=") {
		t.Error(audit)
	}
}

// While a push runs, the button returns that one, however often it's pressed.
func TestOnePushAtATime(t *testing.T) {
	c, two, _ := builders(t, nil)
	var jobs []func()
	var mu sync.Mutex
	c.api.later = func(job func()) {
		mu.Lock()
		defer mu.Unlock()
		jobs = append(jobs, job)
	}
	var all sync.WaitGroup
	seen := make([]string, 8)
	for i := range seen {
		all.Go(func() { seen[i] = c.do("POST", pushHere, "", "Cookie", two).Body.String() })
	}
	all.Wait()
	for _, s := range seen {
		if s != seen[0] || !strings.Contains(s, `"status":"running"`) {
			t.Errorf("%s, not %s", s, seen[0])
		}
	}
	if len(jobs) != 1 {
		t.Fatalf("%d pushes started", len(jobs))
	}
	jobs[0]()
	if s := c.text("SELECT status FROM kaisen_pushes WHERE id != 1"); s != "done" {
		t.Error(s)
	}
	if n := c.text("SELECT COUNT(*) FROM kaisen_inbox WHERE kind = 'push'"); n != "1" {
		t.Errorf("%s messages", n)
	}
}

func TestPushThatFails(t *testing.T) {
	c, two, _ := builders(t, nil)
	for repo, want := range map[string]string{"me/expired": "token_invalid", "me/hangup": "unreachable", "me/garbage": "bad_reply", "me/stuck": "empty_repo", "me/protected": "protected_branch"} {
		c.exec("UPDATE kaisen_builds SET github_repo = ? WHERE id = 1", repo)
		if s := c.want(202, c.do("POST", pushHere, "", "Cookie", two)).Body.String(); !strings.Contains(s, `"status":"error"`) || !strings.Contains(s, `"error_code":"`+want+`"`) {
			t.Errorf("%s: %s", repo, s)
		}
	}
	// what nobody can explain is only in the log
	c.exec("UPDATE kaisen_builds SET github_repo = 'me/app' WHERE id = 1")
	c.api.later = func(job func()) {
		c.exec("ALTER TABLE kaisen_assets RENAME TO kaisen_assets_gone")
		job()
	}
	if s := c.want(202, c.do("POST", pushHere, "", "Cookie", two)).Body.String(); !strings.Contains(s, "Pushing failed unexpectedly.") || strings.Contains(s, "kaisen_assets") {
		t.Error(s)
	}
}
