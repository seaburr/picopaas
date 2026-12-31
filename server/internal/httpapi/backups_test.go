package httpapi

import (
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// withBackupsOn adds what turns backups on to env.
func withBackupsOn(env map[string]string) map[string]string {
	out := map[string]string{"BACKUPS_ENABLED": "1", "BACKUP_BUCKET": "the-bucket", "BACKUP_REGION": "nyc3", "BACKUP_ACCESS_KEY_ID": "k", "BACKUP_SECRET_ACCESS_KEY": "not-the-password"}
	maps.Copy(out, env)
	return out
}

// backedUp gives app 50 one backup of its database and its bucket (runs 1 and 2) and a download of each kind that is ready (3 of
// the run, 4 of the whole), and the platform backup 1 with download 3 for user 1. Called again, it is all as it was.
func (c *client) backedUp() {
	c.t.Helper()
	now := store.Now()
	for _, table := range []string{"backup_runs", "backup_sets", "app_backup_config", "platform_backup_runs"} {
		c.exec("DELETE FROM " + table)
	}
	c.exec("INSERT INTO app_backup_config (app_id, enabled, schedule, last_success_at, last_status, db_repo_bytes, repo_password_enc, created_at) VALUES (50, TRUE, 'daily', ?, 'succeeded', 5, 'x', ?)", now.Ago(2*time.Hour), now.Ago(72*time.Hour))
	c.exec("INSERT INTO backup_sets (id, app_id, `trigger`, created_at) VALUES (1, 50, 'scheduled', ?)", now.Ago(2*time.Hour))
	run := func(id int, kind, trigger string, key, source, set any) {
		c.exec("INSERT INTO backup_runs (id, app_id, kind, `trigger`, status, created_at, finished_at, bytes_added, snapshot_id, export_key, source_run_id, set_id) VALUES (?, 50, ?, ?, 'succeeded', ?, ?, 9, 'snap', ?, ?, ?)",
			id, kind, trigger, now.Ago(2*time.Hour), now.Ago(5*time.Minute), key, source, set)
	}
	run(1, "db", "scheduled", nil, nil, 1)
	run(2, "bucket", "scheduled", nil, nil, 1)
	run(3, "db", "export", "exports/50/3.sql.gz", 1, nil)
	run(4, "package", "export", "exports/50/4.tar.gz", nil, 1)
	for id, trigger := range map[int]string{1: "scheduled", 3: "export"} {
		c.exec("INSERT INTO platform_backup_runs (id, `trigger`, status, created_at, finished_at, bytes_added, repo_bytes, snapshot_id, requested_by) VALUES (?, ?, 'succeeded', ?, ?, 9, 9, 'snap', 1)",
			id, trigger, now.Ago(2*time.Hour), now.Ago(5*time.Minute))
	}
	if c.db.Dialect == store.Postgres {
		for _, table := range []string{"backup_runs", "backup_sets", "platform_backup_runs"} {
			c.text("SELECT setval(pg_get_serial_sequence('" + table + "', 'id'), 1000)")
		}
	}
}

func (c *client) count(q string, args ...any) (n int) {
	c.t.Helper()
	n, err := strconv.Atoi(c.text(q, args...))
	if err != nil {
		c.t.Fatal(err)
	}
	return n
}

// detail is the text of a refusal.
func detail(t *testing.T, raw []byte) string {
	t.Helper()
	return decoded[struct{ Detail string }](t, raw).Detail
}

// TestBackupsOff: without backups the pages still open, and what needs them says why it can't work.
func TestBackupsOff(t *testing.T) {
	for name, tc := range map[string]struct {
		env    map[string]string
		status int
		says   string
	}{
		"off":     {nil, 422, backupsOff},
		"no key":  {map[string]string{"BACKUPS_ENABLED": "1", "BACKUP_BUCKET": "b"}, 503, backupsNotSet},
		"only on": {map[string]string{"BACKUPS_ENABLED": "1"}, 503, backupsNotSet},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := start(t, tc.env)
			admin := c.signup("admin@example.com")
			c.signup("two@example.com")
			c.exec("UPDATE users SET status = 'active'")
			c.oversight()
			c.deployed()
			c.backedUp()
			as := []string{"Cookie", admin}
			for route := range bodies {
				if !strings.Contains(route, "/backup") || strings.Contains(route, "platform") {
					continue
				}
				method, path, _ := strings.Cut(route, " ")
				w := c.do(method, fillPath(path), bodies[route], as...)
				if c.want(tc.status, w); detail(t, w.Body.Bytes()) != tc.says {
					t.Errorf("%s: %s", route, w.Body)
				}
			}
			for _, call := range []string{"POST /apps/50/backups/1/download", "DELETE /apps/50/backups/1", "POST /apps/50/backups/sets/1/download", "DELETE /apps/50/backups/sets/1", "POST /admin/apps/50/backup-sets/1/download"} {
				method, path, _ := strings.Cut(call, " ")
				c.want(tc.status, c.do(method, path, "", as...))
			}
			for _, path := range []string{"/apps/50/backups", "/admin/apps/50/backups", "/admin/apps/50/backup-sets", "/admin/backups", "/admin/health", "/admin/health/backups", "/apps/50/backups/exports"} {
				c.want(200, c.do("GET", path, "", as...))
			}
			c.want(409, c.do("POST", "/admin/health/backups/platform-db/run", "", as...))
		})
	}
}

// TestLinkThatCannotBeSigned: a download without a link is an error, and the log doesn't say that there was one.
func TestLinkThatCannotBeSigned(t *testing.T) {
	c := start(t, withBackupsOn(nil))
	admin := c.signup("admin@example.com")
	c.signup("two@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.oversight()
	c.deployed()
	c.backedUp()
	c.api.cfg.Work.BackupEndpoint = "://"
	for _, path := range []string{"/apps/50/backups/exports/3", "/apps/50/backups/exports/4", "/admin/apps/50/backup-exports/4", "/admin/platform-backups/exports/3"} {
		w := c.do("GET", path, "", "Cookie", admin)
		if c.want(503, w); strings.Contains(w.Body.String(), "://") {
			t.Errorf("%s: %s", path, w.Body)
		}
	}
	if n := c.count("SELECT COUNT(*) FROM audit_log WHERE action LIKE '%download_link'"); n != 0 {
		t.Error(n, "links in the log")
	}
}

// TestPlatformBackup walks through a backup of the platform's database and its download, as on MySQL.
func TestPlatformBackup(t *testing.T) {
	c := start(t, withBackupsOn(nil))
	admin := c.signup("admin@example.com")
	other := c.signup("two@example.com")
	c.exec("UPDATE users SET status = 'active', role = 'platform_admin'")
	c.oversight()
	c.backedUp()
	c.api.cfg.DatabaseURL = "mysql://not-used"
	post := func(path, body, as string) *http.Response { return c.do("POST", path, body, "Cookie", as).Result() }

	if r := post("/admin/health/backups/platform-db/run", "", admin); r.StatusCode != 202 {
		t.Fatal(r.Status)
	}
	if r := post("/admin/health/backups/platform-db/run", "", admin); r.StatusCode != 409 {
		t.Error("two at once", r.Status)
	}
	c.exec("DELETE FROM platform_backup_runs WHERE status = 'queued'")

	const right, wrong = `{"password":"not-the-password"}`, `{"password":"wrong"}`
	for _, tc := range []struct {
		path, body, as string
		status         int
	}{
		{"/admin/platform-backups/1/download", wrong, admin, 403},
		{"/admin/platform-backups/99/download", right, admin, 404},
		{"/admin/platform-backups/3/download", right, admin, 404}, // a download isn't a backup
		{"/admin/platform-backups/1/download", right, admin, 202}, // the one that is ready
		{"/admin/platform-backups/1/download", right, other, 202}, // everyone gets their own
	} {
		if r := post(tc.path, tc.body, tc.as); r.StatusCode != tc.status {
			t.Errorf("%s %s: %s, want %d", tc.path, tc.body, r.Status, tc.status)
		}
	}
	c.want(200, c.do("GET", "/admin/platform-backups/exports/3", "", "Cookie", admin))
	c.want(404, c.do("GET", "/admin/platform-backups/exports/3", "", "Cookie", other))
	for action, want := range map[string]int{"platform_backup.create": 1, "platform_backup.download_refused": 2, "platform_backup.download": 1, "platform_backup.download_link": 1} {
		if n := c.count("SELECT COUNT(*) FROM audit_log WHERE action = '" + action + "'"); n != want {
			t.Errorf("%s: %d lines in the log, want %d", action, n, want)
		}
	}

	// a link never works longer than the download is there
	c.exec("UPDATE platform_backup_runs SET finished_at = ? WHERE id = 3", store.Now().Ago(14*time.Minute))
	w := c.do("GET", "/admin/platform-backups/exports/3", "", "Cookie", admin)
	c.want(200, w)
	out := decoded[struct{ URL string }](t, w.Body.Bytes())
	if _, after, _ := strings.Cut(out.URL, "X-Amz-Expires="); len(after) < 3 || after[2] != '&' {
		t.Error("not less than 100 seconds: ", out.URL)
	}
	page := decoded[map[string]any](t, c.do("GET", "/admin/health/backups", "", "Cookie", admin).Body.Bytes())["platform_db"].(map[string]any)
	if page["active"] != true || page["stale"] != false || page["runs"].([]any)[0].(map[string]any)["export"] == nil {
		t.Error(page)
	}
}

// TestWarming: before the first look at the cluster the health page has what the database knows.
func TestWarming(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	c.api.cfg.Work.Reconciler = true
	w := c.do("GET", "/admin/health", "", "Cookie", admin)
	c.want(200, w)
	if got := decoded[map[string]any](t, w.Body.Bytes()); got["warming"] != true || got["generated_at"] != nil || got["users"].(map[string]any)["total"] != 1.0 {
		t.Error(got)
	}
}

// TestSweptPage: the health page shows what the last sweep stored, and nothing when that can't be read.
func TestSweptPage(t *testing.T) {
	c := start(t, withBackupsOn(nil))
	admin := c.signup("admin@example.com")
	for _, tc := range []struct{ stored, want string }{
		{"", `{"last_run_at":null,"cleaned":{},"errors":[],"orphan_repos":[]}`}, {"{", `{"last_run_at":null,"cleaned":{},"errors":[],"orphan_repos":[]}`}, {"[]", `{"last_run_at":null,"cleaned":{},"errors":[],"orphan_repos":[]}`},
		{`{"last_run_at":"2026-01-01T00:00:00","cleaned":{"jobs":2},"x":1}`, `{"last_run_at":"2026-01-01T00:00:00","cleaned":{"jobs":2},"errors":[],"orphan_repos":[]}`},
	} {
		c.exec("DELETE FROM platform_settings WHERE `key` = 'backup_sweeper_last'")
		if tc.stored != "" {
			c.exec("INSERT INTO platform_settings (`key`, value, updated_at) VALUES ('backup_sweeper_last', ?, ?)", tc.stored, store.Now())
		}
		doc, err := pyjson.Unmarshal(c.do("GET", "/admin/health/backups", "", "Cookie", admin).Body.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		v, _ := doc.(pyjson.Obj).Get("sweeper")
		if got, _ := pyjson.Marshal(v, pyjson.Response); string(got) != tc.want {
			t.Errorf("%s: %s", tc.stored, got)
		}
	}
}
