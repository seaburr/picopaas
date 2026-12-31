package httpapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

const bundleToken = "a-bundle-token-of-the-tests"

var kaisenTables = []string{"kaisen_pushes", "kaisen_inbox", "kaisen_files", "kaisen_secrets", "kaisen_snapshots", "kaisen_bundles", "kaisen_assets", "kaisen_upload_blocklist", "kaisen_events", "kaisen_settings", "kaisen_member_limits", "kaisen_runs", "kaisen_builds"} // what refers to others first

func (c *client) seal(s string) string {
	c.t.Helper()
	token, err := c.api.secrets.Encrypt(s)
	if err != nil {
		c.t.Fatal(err)
	}
	return token
}

// building gives project 50 a build with a bit of everything: 1 is done and has a question left, app 50 is its preview.
func (c *client) building() {
	c.t.Helper()
	c.exec("UPDATE apps SET kaisen_build_id = NULL")
	for _, table := range kaisenTables {
		c.exec("DELETE FROM " + table)
	}
	const at = "2026-01-01 00:00:00"
	c.exec("INSERT INTO kaisen_settings (project_id, anthropic_key_enc, model, effort, cap_run, cap_day, cap_build, github_token_enc, web_access, web_allowed_domains, plan_first, updated_at) "+
		"VALUES (50, ?, 'claude-haiku-5-5', 'low', 2, 8, 30, ?, FALSE, '[]', FALSE, ?)", c.seal("not-a-real-key-of-project"), c.seal("not-a-github-token"), at)
	for id, slug := range []string{1: "tea", 2: "blank"} {
		if slug != "" {
			c.exec("INSERT INTO kaisen_builds (id, project_id, created_by, name, slug, brief, status, created_at, plan_first, browser_errors, used_web) VALUES (?, 50, 2, ?, ?, 'A page about tea.', 'done', ?, FALSE, FALSE, FALSE)", id, slug, slug, at)
		}
	}
	c.exec("UPDATE kaisen_builds SET app_id = 50 WHERE id = 1")
	c.exec("UPDATE apps SET kaisen_build_id = 1 WHERE id = 50")
	c.exec("UPDATE projects SET kaisen_browser_errors_enabled = TRUE, kaisen_uploads_enabled = TRUE WHERE id = 50")
	for path, text := range map[string]string{"index.html": "<h1>Tea</h1> not-the-password", "kaisen.json": `{"runtime": "static"}`} {
		c.exec("INSERT INTO kaisen_files (build_id, path, content, size) VALUES (1, ?, ?, ?)", path, text, len(text))
	}
	c.exec("INSERT INTO kaisen_runs (id, build_id, status, kind, mode, messages, cost_usd, started_by, created_at, finished_at) VALUES (1, 1, 'done', 'build', 'build', ?, 0.5, 2, ?, ?)",
		`[{"role": "user", "content": "Use not-the-password."}, {"role": "assistant", "content": [{"type": "text", "text": "I will."}]}]`, at, at)
	c.exec("INSERT INTO kaisen_inbox (id, build_id, run_id, kind, text, status, created_at) VALUES (1, 1, 1, 'question', 'Is not-the-password right?', 'open', ?)", at)
	c.exec("INSERT INTO kaisen_secrets (build_id, name, value_enc, updated_at) VALUES (1, 'TOKEN', ?, ?)", c.seal("not-the-password"), at)
	c.exec("INSERT INTO kaisen_events (id, project_id, model, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, web_searches, user_id, usd, kind, at) VALUES (1, 50, 'm', 1, 0, 0, 1, 0, 1, 0.01, 'improve', ?)", store.Now())
	c.exec("INSERT INTO kaisen_bundles (build_id, token_hash, sha256, data, created_at) VALUES (1, ?, 'abc', ?, ?)", security.HashAPIKey(bundleToken), []byte("the code"), at)
	c.exec("INSERT INTO kaisen_assets (id, build_id, kind, path, name_orig, mime, ext, size, sha256, orig_sha256, description, version, data, created_at, updated_at) VALUES (1, 1, 'asset', 'uploads/a.png', 'a.png', 'image/png', 'png', 3, ?, ?, '', 1, ?, ?, ?)", strings.Repeat("a", 64), strings.Repeat("b", 64), []byte("png"), at, at)
	c.exec("INSERT INTO kaisen_assets (id, build_id, kind, path, name_orig, mime, ext, size, sha256, orig_sha256, description, version, data, created_by, created_at, updated_at) VALUES (2, 1, 'reference', 'references/a.txt', 'a.txt', 'text/plain', 'txt', 4, ?, ?, '', 1, ?, 2, ?, ?)", strings.Repeat("c", 64), strings.Repeat("c", 64), []byte("text"), at, at)
	if err := c.db.LockProjects(context.Background(), []int64{50}, func(tx *store.Tx) error {
		_, err := kaisen.TakeSnapshot(context.Background(), c.db, tx, 1, "auto", sql.NullInt64{Int64: 1, Valid: true})
		return err
	}); err != nil {
		c.t.Fatal(err)
	}
	c.exec("UPDATE kaisen_snapshots SET id = 1")
	c.exec("UPDATE kaisen_builds SET output_mode = 'github', github_repo = 'me/app', github_auth = 'project' WHERE id = 1")
	c.exec("INSERT INTO kaisen_pushes (id, build_id, started_by, status, message, created_at, finished_at) VALUES (1, 1, 2, 'done', 'Pushed.', ?, ?)", at, at)
	c.api.cfg.KaisenRuntime = "reg.example.com/kaisen-runtime:1"
	c.exec("UPDATE kaisen_files SET content = 'new' WHERE path = 'index.html'")
	if c.db.Dialect == store.Postgres {
		for _, table := range []string{"kaisen_builds", "kaisen_runs", "kaisen_inbox", "kaisen_events", "kaisen_assets", "kaisen_snapshots", "kaisen_pushes", "kaisen_bundles"} {
			c.text("SELECT setval(pg_get_serial_sequence('" + table + "', 'id'), 1000)")
		}
	}
}

// builders is a server where two owns project 50 with its build; three has nothing to do with it.
func builders(t *testing.T, env map[string]string) (c *client, two, three string) {
	c, _, two = writers(t, env)
	c.deployed()
	c.building()
	w := c.want(200, c.do("POST", "/auth/login", `{"email":"three@example.com","password":"not-the-password"}`))
	return c, two, strings.Split(w.Header().Get("Set-Cookie"), ";")[0]
}

// Whoever isn't in the project learns nothing, not even that a build is there, on any of the routes.
func TestBuildsOfOthers(t *testing.T) {
	c, _, three := builders(t, nil)
	before := snapshot(t, c.db.RawForTests())
	for _, r := range routes {
		if !strings.Contains(r.path, "kaisen") || strings.HasPrefix(r.path, "/admin/") || !strings.Contains(r.path, "{build_id}") && !strings.Contains(r.path, "{project_id}") {
			continue
		}
		route := r.method + " " + r.path
		w := c.want(404, c.do(r.method, fillPath(r.path), bodies[route], "Cookie", three))
		missing := strings.NewReplacer("{build_id}", "777", "{project_id}", "777").Replace(r.path)
		if other := c.want(404, c.do(r.method, fillPath(missing), bodies[route], "Cookie", three)); other.Body.String() != w.Body.String() {
			t.Errorf("%s says that the build is there: %s, not %s", route, w.Body, other.Body)
		}
	}
	after := snapshot(t, c.db.RawForTests())
	for table, rows := range after {
		if rows != before[table] {
			t.Errorf("%s changed", table)
		}
	}
	if w := c.want(200, c.do("GET", "/kaisen/builds", "", "Cookie", three)); w.Body.String() != "[]" {
		t.Errorf("the list has %s", w.Body)
	}
	c.want(404, c.do("POST", "/kaisen/builds", `{"project_id":50,"name":"x","brief":"x"}`, "Cookie", three))
}

// No answer holds a secret of the build, the project's key or its GitHub token, wherever the model or a file repeats one.
func TestBuildSecretsStaySecret(t *testing.T) {
	c, two, _ := builders(t, nil)
	c.exec("UPDATE kaisen_files SET content = 'it is not-the-password' WHERE path = 'index.html'")
	for _, r := range routes {
		if !strings.Contains(r.path, "kaisen") || r.guard == kaisenOpen || r.method == "DELETE" {
			continue
		}
		route := r.method + " " + r.path
		w := c.do(r.method, fillPath(r.path), bodies[route], "Cookie", two)
		if w.Code >= 500 {
			t.Errorf("%s: %d %s", route, w.Code, w.Body)
		}
		text := w.Body.String()
		if w.Header().Get("Content-Type") == "application/gzip" {
			text = strings.Join(untar(t, w.Body.Bytes()), "\n")
		}
		for _, secret := range []string{"not-the-password", "not-a-real-key-of-project", "not-a-github-token"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s shows %s", route, secret)
			}
		}
		c.building()
		c.exec("UPDATE kaisen_files SET content = 'it is not-the-password' WHERE path = 'index.html'")
	}
}

func untar(t *testing.T, raw []byte) (out []string) {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	for r := tar.NewReader(z); ; {
		h, err := r.Next()
		if err == io.EOF {
			return out
		} else if err != nil {
			t.Fatal(err)
		}
		text, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, h.Name+": "+string(text))
	}
}

func TestDownload(t *testing.T) {
	c, two, _ := builders(t, nil)
	w := c.want(200, c.do("GET", "/kaisen/builds/1/download", "", "Cookie", two))
	files := untar(t, w.Body.Bytes())
	if len(files) != 5 || !slices.Contains(files, "tea/index.html: new") || !slices.Contains(files, "tea/uploads/a.png: png") {
		t.Errorf("the download has %q", files)
	}
	if d := w.Header().Get("Content-Disposition"); !strings.Contains(d, "tea") || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %v", w.Header())
	}
}

// A bundle is fetched by the preview with its token alone, until Kaisen is off or somebody asks too often.
func TestBundle(t *testing.T) {
	c, _, _ := builders(t, map[string]string{"KAISEN_BUNDLE_FETCH_MAX": "4"})
	get := func(token, ip string) *httptest.ResponseRecorder {
		return c.do("GET", "/kaisen/bundles/"+token+".tar.gz", "", "X-Forwarded-For", ip)
	}
	if w := c.want(200, get(bundleToken, "10.1.1.1")); w.Body.String() != "the code" || w.Header().Get("X-Bundle-Sha256") != "abc" {
		t.Errorf("got %q, %v", w.Body, w.Header())
	}
	c.want(404, get("nope", "10.1.1.1"))
	c.want(404, get(c.text("SELECT token_hash FROM kaisen_bundles"), "10.1.1.1")) // what is stored is no token
	for range 2 {
		get("nope", "10.1.1.1")
	}
	c.want(429, get(bundleToken, "10.1.1.1"))
	c.want(200, get(bundleToken, "10.1.1.2"))
	c.exec("INSERT INTO platform_settings (`key`, value, updated_at) VALUES ('kaisen_enabled', 'false', '2026-01-01 00:00:00')")
	c.api.set.TTL = 0
	c.want(404, get(bundleToken, "10.1.1.3"))
}

// Presses that arrive together: one run, one answer, one stop, one claim, and never more builds than the cap.
func TestTogether(t *testing.T) {
	c, two, _ := builders(t, map[string]string{"KAISEN_MAX_BUILDS_PER_PROJECT": "4"})
	if c.db.Dialect == store.SQLite {
		t.Skip("one writer")
	}
	post := func(path, body string) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder { return c.do("POST", path, body, "Cookie", two) }
	}
	five := func(f func() *httptest.ResponseRecorder) map[int]int { return c.together(f, f, f, f, f) }

	if got := five(post("/kaisen/builds/1/run", "")); got[409] != 4 || c.count("SELECT COUNT(*) FROM kaisen_runs WHERE status = 'queued'") != 1 {
		t.Errorf("runs: %v", got)
	}
	c.building()
	if got := five(post("/kaisen/builds/1/feedback", `{"text":"More."}`)); got[409] != 4 || c.count("SELECT COUNT(*) FROM kaisen_runs WHERE status = 'queued'") != 1 {
		t.Errorf("feedback: %v", got)
	}
	c.building()
	c.exec(`UPDATE kaisen_runs SET status = 'waiting', pending = '{"ask_id": "q", "results": []}'`)
	if got := five(post("/kaisen/builds/1/inbox/1/answer", `{"text":"Yes."}`)); got[409] != 4 || strings.Count(c.text("SELECT messages FROM kaisen_runs"), "Yes.") != 1 {
		t.Errorf("answers: %v", got)
	}
	c.building()
	five(post("/kaisen/builds", `{"project_id":50,"name":"New","brief":"x","start":false,"improve_ids":[1]}`))
	if n := c.count("SELECT COUNT(*) FROM kaisen_builds WHERE deleted_at IS NULL AND project_id = 50"); n != 4 {
		t.Errorf("%d builds, and the cap is 4", n)
	}
	c.building()
	five(post("/kaisen/builds/1/fork", `{}`))
	if n := c.count("SELECT COUNT(*) FROM kaisen_builds WHERE deleted_at IS NULL AND project_id = 50"); n != 4 {
		t.Errorf("%d builds after forks, and the cap is 4", n)
	}
	c.building()
	put := func(i int) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder {
			return c.do("PUT", fmt.Sprintf("/kaisen/builds/1/secrets/S%d", i), `{"value":"not-the-password"}`, "Cookie", two)
		}
	}
	var puts []func() *httptest.ResponseRecorder
	for i := range 25 {
		puts = append(puts, put(i))
	}
	for part := range slices.Chunk(puts, 5) {
		c.together(part...)
	}
	if n := c.count("SELECT COUNT(*) FROM kaisen_secrets"); n != 20 {
		t.Errorf("%d secrets, and the cap is 20", n)
	}
}
