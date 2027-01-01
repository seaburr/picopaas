package httpapi

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/seaburr/picopaas/server/internal/store"
)

// oversight adds what the admin routes work on. Users: 4 pending, 5 rejected without a personal project, 6 stopped by the
// kill switch, 7 a second admin. User 2 gets a key (2) and an app with a subscribed channel in their personal project.
// Projects: 50 is user 2's team, 51 their team that 6's kill switch stopped, 60 suspended on its own, 61 the personal
// project of a suspended user, taken over by a project suspension.
func (c *client) oversight() {
	c.t.Helper()
	now := store.Now()
	for id, role := range map[int]string{4: "user", 5: "user", 6: "user", 7: "platform_admin", 8: "user"} {
		status := map[int]string{4: "pending", 5: "rejected", 6: "suspended", 7: "active", 8: "suspended"}[id]
		c.exec("INSERT INTO users (id, email, password_hash, role, app_limit, status, created_at, must_change_password, theme, onboarding_dismissed) "+
			"VALUES (?, ?, 'x', ?, 1, ?, ?, FALSE, 'dark', FALSE)", id, fmt.Sprintf("u%d@example.com", id), role, status, now)
	}
	project := func(id, owner int, slug, status string, personal, byUser bool, kill any) {
		c.exec("INSERT INTO projects (id, name, slug, is_personal, created_by, created_at, status, suspended_by_user, suspended_kill_user_id, "+
			"kaisen_uploads_enabled, kaisen_browser_errors_enabled, kaisen_web_search_enabled) VALUES (?, 'P', ?, ?, ?, ?, ?, ?, ?, FALSE, FALSE, TRUE)",
			id, slug, personal, owner, now, status, byUser, kill)
		c.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (?, ?, 'owner', ?)", id, owner, now)
	}
	project(50, 2, "team-50", "active", false, false, nil)
	project(51, 6, "team-51", "suspended", false, false, 6)
	c.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (50, 8, 'owner', ?)", now)
	project(60, 2, "team-60", "suspended", false, false, nil)
	project(61, 8, "personal-8", "suspended", true, false, nil)
	project(66, 6, "personal-6", "suspended", true, true, nil)
	app := func(id, owner int, project any, via any) {
		status := "running"
		if via != nil {
			status = "suspended"
		}
		c.exec("INSERT INTO apps (id, owner_id, project_id, name, hostname, image, port, want_db, want_storage, status, suspended_via, created_at) "+
			"VALUES (?, ?, ?, 'a', ?, 'x', 80, FALSE, FALSE, ?, ?, ?)", id, owner, project, fmt.Sprintf("host-%d", id), status, via, now)
	}
	app(20, 2, nil, nil)
	app(50, 2, 50, nil)
	c.exec("UPDATE apps SET custom_domain = 'fifty.example.net', custom_domain_token = 'fifty-token', custom_domain_status = 'pending', platform_subdomain = 'fifty' WHERE id = 50")
	app(51, 6, 51, "project")
	app(60, 2, 60, "project")
	app(61, 8, 61, "project")
	app(66, 6, 66, "user")
	app(67, 6, 66, "admin")
	c.exec("INSERT INTO notification_channels (app_id, kind, name, url_encrypted, url_host, events, enabled, created_at) "+
		"VALUES (20, 'webhook', 'n', 'x', 'example.com', '[\"app_suspended\"]', TRUE, ?)", now)
	key := func(id, user int, disabled, via any) {
		c.exec("INSERT INTO api_keys (id, user_id, hashed, prefix, scope, created_at, disabled_at, disabled_via) VALUES (?, ?, ?, 'p', 'full', ?, ?, ?)",
			id, user, fmt.Sprint("hash", id), now, disabled, via)
	}
	key(2, 2, nil, nil)
	key(3, 6, now, "user")
	if c.db.Dialect == store.Postgres { // its counters don't notice rows with their own id
		for _, table := range []string{"users", "projects", "apps", "api_keys"} {
			c.text("SELECT setval(pg_get_serial_sequence('" + table + "', 'id'), 1000)")
		}
	}
}

func (c *client) text(q string, args ...any) (s string) {
	c.t.Helper()
	if err := c.db.RawForTests().QueryRow(q, args...).Scan(&s); err != nil {
		c.t.Fatal(q, err)
	}
	return s
}

// The kill switch and its undo touch exactly what they say, and what an admin stopped separately stays stopped.
func TestKillSwitch(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	c.signup("two@example.com")
	c.signup("three@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.oversight()

	c.want(200, c.do("POST", "/admin/users/6/restore-all", "", "Cookie", admin))
	for id, want := range map[int]string{51: "pending", 66: "pending", 67: "suspended", 60: "suspended"} {
		if got := c.text("SELECT status FROM apps WHERE id = ?", id); got != want {
			t.Errorf("app %d is %s, want %s", id, got, want)
		}
	}
	c.want(409, c.do("POST", "/admin/users/6/restore-all", "", "Cookie", admin))

	c.want(200, c.do("POST", "/admin/users/2/suspend-all", `{"reason":"compromised"}`, "Cookie", admin))
	for _, id := range []int{20, 50} {
		if got := c.text("SELECT status FROM apps WHERE id = ?", id); got != "suspended" {
			t.Errorf("app %d is still %s", id, got)
		}
	}
	if n := c.text("SELECT COUNT(*) FROM notification_outbox"); n != "1" {
		t.Errorf("%s notices queued, want 1", n)
	}
	c.want(200, c.do("POST", "/admin/users/2/restore-all", "", "Cookie", admin))
	if got := c.text("SELECT status FROM apps WHERE id = 60"); got != "suspended" {
		t.Error("restore-all lifted a project an admin had suspended on its own")
	}
	if n := c.text("SELECT COUNT(*) FROM api_keys WHERE disabled_at IS NOT NULL"); n != "0" {
		t.Errorf("%s keys still disabled", n)
	}
}

// A broken notification channel must not get in the way of stopping an app.
func TestSuspendSurvivesABrokenChannel(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	c.signup("two@example.com")
	c.signup("three@example.com")
	c.oversight()
	c.exec("UPDATE notification_channels SET events = '{\"not\": \"a list\"}'")
	c.want(200, c.do("POST", "/admin/users/2/suspend", `{"reason":"x"}`, "Cookie", admin))
	if got := c.text("SELECT status FROM apps WHERE id = 20"); got != "suspended" {
		t.Errorf("the app is %s", got)
	}
}

// Two administrators who demote each other at the same moment: one stays (K174).
func TestDemoteRace(t *testing.T) {
	c := start(t, nil)
	cookies := []string{c.signup("admin@example.com"), c.signup("two@example.com")}
	for range 5 {
		c.exec("UPDATE users SET role = 'platform_admin', status = 'active'")
		var wg sync.WaitGroup
		for i, cookie := range cookies {
			wg.Go(func() { c.do("POST", fmt.Sprintf("/admin/users/%d/demote", 2-i), "", "Cookie", cookie) })
		}
		wg.Wait()
		if n := c.text("SELECT COUNT(*) FROM users WHERE role = 'platform_admin'"); n != "1" {
			t.Fatalf("%s administrators left", n)
		}
	}
}

// A key acts with its owner's rights of the moment, not with those from when it was made. The web session does too.
func TestDemotionTakesRightsFromKeys(t *testing.T) {
	c := start(t, nil)
	admin, two := c.signup("admin@example.com"), c.signup("two@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.want(200, c.do("POST", "/admin/users/2/promote", "", "Cookie", admin))
	_, key := c.key(two, `{"scope":"full"}`)
	c.want(200, c.do("GET", "/admin/banner", "", "Authorization", "Bearer "+key))
	c.want(200, c.do("GET", "/admin/users", "", "Cookie", two))
	c.want(200, c.do("POST", "/admin/users/2/demote", "", "Cookie", admin))

	tried := 0
	for _, r := range routes {
		if !strings.HasPrefix(r.path, "/admin/") {
			continue
		}
		tried++
		for _, as := range [][]string{{"Authorization", "Bearer " + key}, {"Cookie", two}} {
			if w := c.do(r.method, fillPath(r.path), bodies[r.method+" "+r.path], as...); w.Code != 403 || !strings.Contains(w.Body.String(), "This needs administrator access.") {
				t.Errorf("%s %s with the old %s: %d %s", r.method, r.path, as[0], w.Code, w.Body)
			}
		}
	}
	if tried < 25 {
		t.Errorf("only %d admin routes tried", tried)
	}
	if w := c.want(200, c.do("GET", "/auth/me", "", "Authorization", "Bearer "+key)); !strings.Contains(w.Body.String(), `"role":"user"`) {
		t.Errorf("the key still says %s", w.Body)
	}
}

func TestAuditExport(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	const n = auditBatch*2 + 7
	tx, err := c.db.RawForTests().Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if _, err := tx.Exec("INSERT INTO audit_log (at, actor_email, action, detail) VALUES (?, '=SUM(A1)', 'x', ?)", store.Now(), fmt.Sprintf("row \"%d\",\nx", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	total := c.text("SELECT COUNT(*) FROM audit_log")

	rows, err := csv.NewReader(c.want(200, c.do("GET", "/admin/audit/export", "", "Cookie", admin)).Body).ReadAll()
	if err != nil || fmt.Sprint(len(rows)-1) != total {
		t.Fatalf("%d CSV rows of %s, %v", len(rows)-1, total, err)
	}
	if rows[1][2] != "'=SUM(A1)" || rows[1][6] != fmt.Sprintf("row \"%d\",\nx", n-1) {
		t.Errorf("first row %q", rows[1])
	}
	var list []map[string]any
	w := c.want(200, c.do("GET", "/admin/audit/export?format=json", "", "Cookie", admin))
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != len(rows) { // one more: the first export
		t.Fatalf("%d JSON rows, %v", len(list), err)
	}
}

func TestAuditEncoders(t *testing.T) {
	none := func(func(*auditRow) error) error { return nil }
	var b strings.Builder
	if err := auditJSON(&b, none); err != nil || b.String() != "[]" {
		t.Errorf("no rows as JSON: %q, %v", b.String(), err)
	}
	broken := errors.New("connection lost")
	fails := func(func(*auditRow) error) error { return broken }
	one := func(yield func(*auditRow) error) error { return yield(&auditRow{action: "x"}) }
	for name, encode := range map[string]func(io.Writer, func(func(*auditRow) error) error) error{"csv": auditCSV, "json": auditJSON} {
		if err := encode(io.Discard, fails); !errors.Is(err, broken) {
			t.Errorf("%s: a failed read gives %v", name, err)
		}
		r, w := io.Pipe()
		r.CloseWithError(broken)
		if err := encode(w, one); !errors.Is(err, broken) {
			t.Errorf("%s: a failed write gives %v", name, err)
		}
	}
}

// A download that fails halfway must not look complete.
func TestFailedDownloadCutsTheConnection(t *testing.T) {
	s := &Server{}
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Errorf("recovered %v", v)
		}
	}()
	s.write(httptest.NewRecorder(), &response{status: 200, stream: func(io.Writer) error { return errors.New("connection lost") }})
	t.Error("the response ended normally")
}

// The banner's text was a title and a text of plain words once. What was saved then still shows, until the next save.
func TestBannerFromBeforeMarkdown(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	shows := func(want string) {
		t.Helper()
		var b struct{ Text string }
		if err := json.Unmarshal(c.want(200, c.do("GET", "/api/banner", "")).Body.Bytes(), &b); err != nil || b.Text != want {
			t.Fatalf("the banner says %q, not %q (%v)", b.Text, want, err)
		}
	}
	shows(bannerText)
	c.setting("banner_text", "Back at noon.")
	shows("Back at noon.")
	c.setting("banner_title", "Maintenance")
	shows("**Maintenance** Back at noon.")
	long := strings.Repeat("é", 254) + " ☃ " + strings.Repeat("x", 243) // the space at the end of the first part stays
	for _, text := range []string{long, "Short.\n\n- again"} {
		body, _ := json.Marshal(map[string]any{"enabled": true, "level": "info", "text": text})
		c.want(200, c.do("PUT", "/admin/banner", string(body), "Cookie", admin))
		shows(text)
	}
}
