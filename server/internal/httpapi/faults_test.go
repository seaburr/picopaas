package httpapi

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// tables that a request may still write to when it fails: throttles count attempts, and the audit log is best effort.
var sideTables = []string{"auth_throttle", "audit_log", "security_alerts"}

func snapshot(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range append(slices.Clone(kaisenTables), "users", "projects", "project_members", "project_invites", "api_keys", "platform_settings", "platform_init", "auth_throttle", "audit_log", "apps", "app_env_vars", "app_events", "app_databases", "app_storage", "app_image_history", "app_registry_logins", "security_alerts", "notification_outbox", "notification_channels", "app_jobs", "app_runs", "db_servers", "app_backup_config", "backup_runs", "backup_sets", "platform_backup_runs") {
		rows, err := db.Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for i, c := range cols {
				if c != "last_used_at" { // a key's bookkeeping may be saved before the failure
					out[table] += fmt.Sprintf("%v|", vals[i])
				}
			}
			out[table] += "\n"
		}
		rows.Close()
	}
	return out
}

// TestDatabaseFailures makes each statement of each route fail in turn. A failed request must answer a bare 500, leak
// nothing, and leave no half-finished change behind.
func TestDatabaseFailures(t *testing.T) {
	storetest.SQLiteOnly(t)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	calls := []struct {
		method, path, body, as string
		status                 int
	}{
		{"POST", "/auth/register", `{"email":"new@example.com","password":"not-the-password","accept_terms":true}`, "", 201},
		{"POST", "/auth/register", `{"email":"two@example.com","password":"not-the-password","accept_terms":true}`, "", 201},
		{"POST", "/auth/login", `{"email":"admin@example.com","password":"not-the-password"}`, "", 200},
		{"POST", "/auth/login", `{"email":"admin@example.com","password":"wrong-one"}`, "", 401},
		{"GET", "/auth/me", "", "admin", 200},
		{"GET", "/auth/me", "", "key", 200},
		{"PATCH", "/auth/me", `{"theme":"light"}`, "admin", 200},
		{"POST", "/auth/change-password", `{"current_password":"not-the-password","new_password":"not-the-password-2"}`, "admin", 204},
		{"GET", "/bootstrap", "", "admin", 200},
		{"POST", "/api/keys", `{"name":"ci"}`, "admin", 201},
		{"GET", "/api/keys", "", "admin", 200},
		{"DELETE", "/api/keys/1", "", "admin", 204},
		{"POST", "/projects", `{"name":"New"}`, "admin", 201},
		{"GET", "/projects", "", "admin", 200},
		{"GET", "/projects/3", "", "admin", 200},
		{"PATCH", "/projects/3", `{"name":"Other"}`, "admin", 200},
		{"DELETE", "/projects/3", "", "admin", 204},
		{"GET", "/projects/3/members", "", "admin", 200},
		{"PATCH", "/projects/3/members/2", `{"role":"member"}`, "admin", 200},
		{"PATCH", "/projects/3/members/2", `{"role":"owner"}`, "admin", 200},
		{"DELETE", "/projects/3/members/2", "", "admin", 204},
		{"POST", "/projects/3/leave", "", "two", 204},
		{"POST", "/projects/3/invites", `{"email":"x@example.com"}`, "admin", 201},
		{"GET", "/projects/3/invites", "", "admin", 200},
		{"DELETE", "/projects/3/invites/1", "", "admin", 204},
		{"POST", "/invites/open-invite/accept", "", "three", 200},
		{"GET", "/admin/settings", "", "admin", 200},
		{"PUT", "/admin/settings", `{"settings":{"max_replicas":4,"holiday_snow":false,"max_apps_per_user":50}}`, "admin", 200},
		{"PUT", "/admin/banner", `{"enabled":true,"level":"info","text":"**Hi** There"}`, "admin", 200},
		{"POST", "/root/admin-reset", "", "root", 200},
		{"GET", "/admin/users", "", "admin", 200},
		{"PATCH", "/admin/users/2", `{"app_limit":3}`, "admin", 200},
		{"DELETE", "/admin/users/8", "", "admin", 204},
		{"POST", "/admin/users/5/approve", "", "admin", 200},
		{"POST", "/admin/users/4/reject", "", "admin", 204},
		{"POST", "/admin/users/2/suspend", `{"reason":"x"}`, "admin", 200},
		{"POST", "/admin/users/2/suspend", `{"reason":"x"}`, "key", 200},
		{"POST", "/admin/users/6/unsuspend", "", "admin", 200},
		{"POST", "/admin/users/2/suspend-all", `{"reason":"x"}`, "admin", 200},
		{"POST", "/admin/users/2/suspend-all?dry_run=1", "", "key", 200},
		{"POST", "/admin/users/6/restore-all", "", "admin", 200},
		{"POST", "/admin/users/2/promote", "", "admin", 200},
		{"POST", "/admin/users/7/demote", "", "admin", 200},
		{"DELETE", "/admin/users/7", "", "admin", 400},
		{"POST", "/admin/users/2/reset-password", "", "admin", 200},
		{"GET", "/admin/users/2/api-keys", "", "admin", 200},
		{"DELETE", "/admin/users/2/api-keys/2", "", "admin", 204},
		{"POST", "/admin/users/2/api-keys/2/disable", `{"reason":"x"}`, "admin", 200},
		{"POST", "/admin/users/6/api-keys/3/enable", "", "admin", 200},
		{"GET", "/admin/projects?q=a", "", "admin", 200},
		{"PATCH", "/admin/projects/3", `{"app_limit":2}`, "admin", 200},
		{"GET", "/admin/projects/3/features", "", "admin", 200},
		{"PUT", "/admin/projects/3/features", `{"kaisen_uploads":true}`, "admin", 200},
		{"POST", "/admin/projects/50/suspend", `{"reason":"x"}`, "admin", 200},
		{"POST", "/admin/projects/50/suspend", `{"reason":"x"}`, "key", 200},
		{"POST", "/admin/projects/60/unsuspend", "", "admin", 200},
		{"POST", "/admin/projects/61/unsuspend", "", "admin", 200},
		{"GET", "/admin/suspensions", "", "admin", 200},
		{"GET", "/admin/audit", "", "admin", 200},
		{"GET", "/apps", "", "two", 200},
		{"GET", "/apps?project_id=50", "", "two", 200},
		{"GET", "/apps/50", "", "two", 200},
		{"POST", "/apps", bodies["POST /apps"], "two", 201},
		{"PATCH", "/apps/50", bodies["PATCH /apps/{app_id}"], "two", 200},
		{"POST", "/apps/spec", bodies["POST /apps/spec"], "two", 200},
		{"POST", "/apps/spec", strings.Replace(bodies["POST /apps/spec"], "name: new", "name: a", 1), "two", 200},
		{"POST", "/apps/50/move", `{"project_id":3}`, "two", 200},
		{"DELETE", "/apps/50", "", "two", 204},
		{"GET", "/apps/50/registry-logins", "", "two", 200},
		{"PUT", "/apps/50/registry-login", bodies["PUT /apps/{app_id}/registry-login"], "two", 200},
		{"DELETE", "/apps/50/registry-logins/reg.example.com", "", "two", 204},
		{"PUT", "/apps/50/domain", `{"host":"new.example.net"}`, "two", 200},
		{"POST", "/apps/50/domain/verify", "", "two", 200},
		{"DELETE", "/apps/50/domain", "", "two", 200},
		{"POST", "/apps/50/rotate-credentials", `{"target":"db"}`, "two", 200},
		{"POST", "/apps/50/rotate-credentials", `{"target":"storage"}`, "two", 200},
		{"GET", "/apps/50/logs", "", "two", 200},
		{"GET", "/apps/50/pods/web/events", "", "two", 200},
		{"GET", "/apps/50/metrics-history", "", "two", 200},
		{"GET", "/metrics", "", "admin", 200},
		{"GET", "/.well-known/security.txt", "", "", 404},
		{"GET", "/apps/50/events", "", "two", 200},
		{"POST", "/apps/50/alerts/event/dismiss", "", "two", 200},
		{"POST", "/apps/50/alerts/image_update/dismiss", "", "two", 200},
		{"POST", "/apps/50/events/1/dismiss", "", "two", 200},
		{"DELETE", "/apps/50/events/2/dismiss", "", "two", 200},
		{"POST", "/apps/50/restart", "", "two", 200},
		{"POST", "/apps/50/check-image", "", "two", 200},
		{"GET", "/apps/50/image-history", "", "two", 200},
		{"POST", "/apps/50/rollback", `{"digest":"sha256:old"}`, "two", 200},
		{"POST", "/apps/50/storage/presign", `{"method":"PUT","key":"a","content_length":5}`, "two", 200},
		{"GET", "/apps/50/storage/usage", "", "two", 200},
		{"POST", "/apps/50/storage/delete", `{"prefix":"a/"}`, "two", 200},
		{"GET", "/apps/50/database/usage", "", "two", 200},
		{"GET", "/apps/50/wiring", "", "two", 200},
		{"GET", "/apps/50/wiring", "", "admin", 200},
		{"GET", "/apps/50/jobs", "", "two", 200},
		{"POST", "/apps/50/jobs", bodies["POST /apps/{app_id}/jobs"], "two", 201},
		{"GET", "/apps/50/jobs/1", "", "two", 200},
		{"PATCH", "/apps/50/jobs/1", bodies["PATCH /apps/{app_id}/jobs/{job_id}"], "two", 200},
		{"DELETE", "/apps/50/jobs/1", "", "two", 204},
		{"GET", "/apps/50/jobs/1/logs", "", "two", 200},
		{"POST", "/apps/50/runs", bodies["POST /apps/{app_id}/runs"], "two", 201},
		{"GET", "/apps/50/runs", "", "two", 200},
		{"GET", "/apps/50/runs/1", "", "two", 200},
		{"GET", "/apps/50/runs/1/logs", "", "two", 200},
		{"POST", "/apps/50/sleep", "", "two", 200},
		{"POST", "/apps/50/wake", "", "two", 200},
		{"GET", "/apps/50/notifications", "", "two", 200},
		{"POST", "/apps/50/notifications", bodies["POST /apps/{app_id}/notifications"], "two", 201},
		{"PATCH", "/apps/50/notifications/2", bodies["PATCH /apps/{app_id}/notifications/{channel_id}"], "two", 200},
		{"DELETE", "/apps/50/notifications/2", "", "two", 204},
		{"POST", "/apps/50/notifications/2/test", "", "two", 200},
		{"GET", "/apps/50/deploy-hook", "", "two", 200},
		{"POST", "/apps/50/deploy-hook", "", "two", 201},
		{"DELETE", "/apps/50/deploy-hook", "", "two", 204},
		{"POST", "/hooks/deploy/" + hookToken, `{"tag":"2"}`, "", 200},
		{"POST", "/hooks/deploy/" + hookToken, "", "", 200},
		{"GET", "/templates", "", "two", 200},
		{"GET", "/admin/apps", "", "admin", 200},
		{"DELETE", "/admin/apps/50", "", "admin", 204},
		{"POST", "/admin/apps/20/suspend", `{"reason":"x"}`, "admin", 200},
		{"POST", "/admin/apps/50/suspend", `{"reason":"x"}`, "key", 200},
		{"POST", "/admin/apps/66/suspend", `{"reason":"x"}`, "key", 200},
		{"POST", "/admin/apps/50/unsuspend", "", "admin", 200},
		{"PUT", "/admin/apps/50/platform-host", `{"subdomain":"blog"}`, "admin", 200},
		{"DELETE", "/admin/apps/50/platform-host", "", "admin", 200},
		{"PUT", "/admin/apps/50/replicas", `{"replicas":2}`, "admin", 200},
		{"PATCH", "/admin/apps/50/resources", `{"cpu_limit_m":300}`, "admin", 200},
		{"GET", "/admin/security-alerts?status=all", "", "admin", 200},
		{"GET", "/admin/security-alerts/summary", "", "admin", 200},
		{"POST", "/admin/security-alerts/1/acknowledge", "", "admin", 200},
		{"GET", "/admin/abuse/summary", "", "admin", 200},
		{"GET", "/admin/abuse/apps", "", "admin", 200},
		{"GET", "/admin/abuse/apps/50", "", "admin", 200},
		{"POST", "/admin/abuse/apps/50/acknowledge-all", "", "admin", 200},
		{"GET", "/admin/db-servers", "", "admin", 200},
		{"POST", "/admin/db-servers", bodies["POST /admin/db-servers"], "admin", 201},
		{"PATCH", "/admin/db-servers/1", bodies["PATCH /admin/db-servers/{server_id}"], "admin", 200},
		{"DELETE", "/admin/db-servers/2", "", "admin", 204},
		{"GET", "/apps/50/backups", "", "two", 200},
		{"POST", "/apps/50/backups", "", "two", 202},
		{"PATCH", "/apps/50/backups", `{"schedule":"weekly"}`, "two", 200},
		{"POST", "/apps/50/backups/1/restore", `{"confirm":"a"}`, "two", 202},
		{"POST", "/apps/50/backups/2/download", "", "two", 202},
		{"GET", "/apps/50/backups/exports", "", "two", 200},
		{"GET", "/apps/50/backups/exports/3", "", "two", 200},
		{"DELETE", "/apps/50/backups/2", "", "two", 202},
		{"POST", "/apps/50/backups/sets/1/download", "", "two", 202},
		{"DELETE", "/apps/50/backups/sets/1", "", "two", 202},
		{"GET", "/apps/50/advice", "", "two", 200},
		{"GET", "/admin/apps/50/backups", "", "admin", 200},
		{"PUT", "/admin/apps/50/backups", `{"admin_disabled":true,"reason":"x","max_bytes":2000000}`, "admin", 200},
		{"GET", "/admin/apps/50/backup-sets", "", "admin", 200},
		{"POST", "/admin/apps/50/backup-sets/1/download", "", "admin", 202},
		{"GET", "/admin/apps/50/backup-exports/4", "", "admin", 200},
		{"GET", "/admin/backups", "", "admin", 200},
		{"POST", "/admin/backups/1/restore", `{"target_app_id":50,"overwrite_source":true}`, "admin", 202},
		{"GET", "/admin/health", "", "admin", 200},
		{"GET", "/admin/health/backups", "", "admin", 200},
		{"POST", "/admin/health/backups/platform-db/run", "", "admin", 202},
		{"POST", "/admin/platform-backups/1/download", `{"password":"not-the-password"}`, "admin", 202},
		{"GET", "/admin/platform-backups/exports/3", "", "admin", 200},
		{"GET", "/admin/advice", "", "admin", 200},
		{"GET", "/admin/health/logs/pods", "", "admin", 200},
		{"GET", "/admin/health/logs?" + oneLog, "", "admin", 200},
		{"GET", "/admin/health/logs/download?" + oneLog, "", "admin", 200},
		{"GET", "/projects/50/kaisen", "", "two", 200},
		{"PUT", "/projects/50/kaisen", bodies["PUT /projects/{project_id}/kaisen"], "two", 200},
		{"GET", "/projects/50/kaisen/members", "", "two", 200},
		{"PUT", "/projects/50/kaisen/members/2", `{"cap_day":1}`, "two", 200},
		{"GET", "/projects/50/kaisen/spend", "", "two", 200},
		{"GET", "/kaisen/spend?project_id=50", "", "two", 200},
		{"GET", "/kaisen/builds", "", "two", 200},
		{"POST", "/kaisen/builds", strings.Replace(bodies["POST /kaisen/builds"], `"start":true`, `"start":false`, 1), "two", 201},
		{"POST", "/kaisen/builds", `{"project_id":50,"name":"New","brief":"A page.","improve_ids":[1]}`, "admin", 201},
		{"GET", "/kaisen/builds/1", "", "two", 200},
		{"DELETE", "/kaisen/builds/1", "", "two", 204},
		{"DELETE", "/kaisen/builds/1?delete_app=1", "", "two", 204},
		{"POST", "/kaisen/builds/1/run", "", "two", 200},
		{"POST", "/kaisen/builds/1/runs/1/interrupt", "", "two", 200},
		{"POST", "/kaisen/builds/1/runs/1/stop", "", "two", 200},
		{"GET", "/kaisen/builds/1/runs/1/diff", "", "two", 200},
		{"POST", "/kaisen/builds/1/fork", `{"snapshot_id":1}`, "two", 201},
		{"POST", "/kaisen/builds/1/feedback", `{"text":"More."}`, "two", 200},
		{"POST", "/kaisen/builds/1/feedback", `{"text":"Why?","mode":"discuss"}`, "two", 200},
		{"POST", "/kaisen/builds/1/inbox/1/answer", `{"text":"Red."}`, "two", 200},
		{"POST", "/kaisen/builds/1/inbox/1/dismiss", "", "two", 200},
		{"GET", "/kaisen/builds/1/files/index.html", "", "two", 200},
		{"GET", "/kaisen/builds/1/snapshots", "", "two", 200},
		{"GET", "/kaisen/builds/1/snapshots/1/diff", "", "two", 200},
		{"POST", "/kaisen/builds/1/snapshots/1/restore", "", "two", 200},
		{"GET", "/kaisen/builds/1/download", "", "two", 200},
		{"PUT", "/kaisen/builds/1/instructions", `{"text":"Be brief."}`, "two", 200},
		{"GET", "/kaisen/builds/1/secrets", "", "two", 200},
		{"PUT", "/kaisen/builds/1/secrets/NEW", `{"value":"not-the-password"}`, "two", 200},
		{"DELETE", "/kaisen/builds/1/secrets/TOKEN", "", "two", 200},
		{"GET", "/kaisen/builds/1/foundation-admin", "", "two", 200},
		{"GET", "/kaisen/builds/1/output", "", "two", 200},
		{"PUT", "/kaisen/builds/1/output", bodies["PUT /kaisen/builds/{build_id}/output"], "two", 200},
		{"GET", "/kaisen/builds/1/browser-errors", "", "two", 200},
		{"PUT", "/kaisen/builds/1/browser-errors", `{"enabled":true}`, "two", 200},
		{"GET", "/kaisen/builds/1/uploads", "", "two", 200},
		{"POST", "/kaisen/builds/1/uploads?kind=reference&filename=b.txt", "b", "two", 201},
		{"POST", "/kaisen/builds/1/uploads?kind=asset&filename=b.png", redPicture, "two", 201},
		{"PUT", "/kaisen/builds/1/uploads/1?description=x", redPicture, "two", 200},
		{"PATCH", "/kaisen/builds/1/uploads/1", `{"description":"A logo"}`, "two", 200},
		{"DELETE", "/kaisen/builds/1/uploads/1", "", "two", 204},
		{"GET", "/kaisen/builds/1/uploads/1/content", "", "two", 200},
		{"POST", "/projects/50/kaisen/test/anthropic", "", "two", 200},
		{"POST", "/kaisen/improve-brief", `{"project_id":50,"brief":"Tea."}`, "two", 200},
		{"POST", "/kaisen/builds/1/output/test", "", "two", 200},
		{"POST", "/kaisen/builds/1/push", "", "two", 202},
		{"GET", "/kaisen/builds/1/push/1", "", "two", 200},
		{"POST", "/kaisen/builds/1/deploy", "", "two", 200},
		{"POST", "/kaisen/builds/2/deploy", "", "two", 200},
		{"GET", "/admin/projects/50/kaisen-uploads", "", "admin", 200},
		{"PUT", "/admin/projects/50/kaisen-uploads", `{"enabled":false}`, "admin", 200},
		{"GET", "/admin/kaisen/uploads", "", "admin", 200},
		{"GET", "/admin/kaisen/uploads/summary", "", "admin", 200},
		{"DELETE", "/admin/kaisen/builds/1/uploads/1?reason=x&suspend_app=1", "", "admin", 200},
		{"GET", "/kaisen/bundles/" + bundleToken + ".tar.gz", "", "", 200},
	}
	root := strings.Repeat("root-key-for-tests-", 2)
	for _, call := range calls {
		t.Run(call.method+" "+call.path, func(t *testing.T) {
			t.Parallel()
			c := start(t, withBackupsOn(map[string]string{"ROOT_MANAGEMENT_KEY": root, "VOLUMES_ENABLED": "1"}))
			as := map[string][]string{"": nil, "root": {"Authorization", "Bearer " + root}}
			for _, u := range []string{"admin", "two", "three"} {
				as[u] = []string{"Cookie", c.signup(u + "@example.com")}
			}
			_, key := c.key(as["admin"][1], "")
			as["key"] = []string{"Authorization", "Bearer " + key}
			c.want(201, c.do("POST", "/projects", `{"name":"Team"}`, as["admin"]...))
			c.exec("UPDATE users SET status = 'active'")
			// ids: personal projects 1, 2, 4 depend on signup order, so pin the team's
			c.exec("UPDATE project_members SET project_id = 99 WHERE project_id = 3")
			c.exec("UPDATE projects SET id = 99 WHERE id = 3")
			c.exec("UPDATE project_members SET project_id = 3 WHERE project_id = 4")
			c.exec("UPDATE projects SET id = 3 WHERE id = 4")
			c.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (3, 2, ?, ?)",
				map[bool]string{true: "member", false: "owner"}[call.body == `{"role":"owner"}`], store.Now())
			c.exec("INSERT INTO project_invites (project_id, token_hash, role, invited_by, created_at, expires_at) VALUES (3, ?, 'member', 1, ?, '2099-01-01 00:00:00')",
				tokenHash("open-invite"), store.Now())
			if strings.HasPrefix(call.path, "/admin/users") || strings.HasPrefix(call.path, "/admin/projects") || call.path == "/admin/suspensions" || strings.Contains(call.path, "/apps") || strings.HasPrefix(call.path, "/hooks") || strings.HasPrefix(call.path, "/admin/security") || strings.HasPrefix(call.path, "/admin/db") ||
				strings.HasPrefix(call.path, "/admin/health") || strings.Contains(call.path, "backup") || strings.HasSuffix(call.path, "/advice") || strings.Contains(call.path, "kaisen") {
				c.oversight()
				if call.path != "/apps/spec" { // a spec can't take a database away
					c.deployed()
					c.flagged()
					c.backedUp()
					if strings.Contains(call.path, "kaisen") {
						c.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (50, 1, 'owner', '2026-01-01 00:00:00')")
						c.building()
					}
					if strings.HasSuffix(call.path, "/download") && !strings.Contains(call.path, "/2/") { // not the ones that are ready
						c.exec("DELETE FROM backup_runs WHERE `trigger` = 'export'")
						c.exec("DELETE FROM platform_backup_runs WHERE `trigger` = 'export'")
					}
				}
				c.exec("UPDATE projects SET app_limit = 9 WHERE id = 50")
			}
			if strings.HasSuffix(call.path, "apps/50/unsuspend") {
				c.exec("UPDATE apps SET status = 'suspended', suspended_via = 'admin' WHERE id = 50")
			}
			if strings.HasPrefix(call.path, "/admin/backups/") { // nothing is restored over an app that runs
				c.exec("UPDATE apps SET status = 'suspended', suspended_via = 'admin' WHERE id = 50")
			}
			if strings.HasSuffix(call.path, "/foundation-admin") {
				c.exec("UPDATE kaisen_files SET content = '{\"runtime\": \"python\", \"database\": true, \"foundation\": true}' WHERE path = 'kaisen.json'")
				c.exec("INSERT INTO kaisen_secrets (build_id, name, value_enc, updated_at) VALUES (1, 'KAISEN_ADMIN_PASSWORD', ?, '2026-01-01 00:00:00')", c.seal("not-the-password"))
			}
			if strings.HasSuffix(call.path, "/deploy") { // 1 has an app with resources, 2 has none yet and brings a foundation
				c.exec(`UPDATE kaisen_files SET content = '{"runtime": "python", "database": "mysql", "bucket": true, "jobs": [{"name": "a", "schedule": "0 3 * * *", "command": ["b"]}]}' WHERE path = 'kaisen.json'`)
				c.exec(`INSERT INTO kaisen_files (build_id, path, content, size) VALUES (2, 'kaisen.json', '{"runtime": "python", "database": "mysql", "foundation": true, "test": "x"}', 9), (2, 'fastapi.py', 'x', 1)`)
			}
			if strings.Contains(call.path, "/interrupt") {
				c.exec("UPDATE kaisen_runs SET status = 'running'")
			}
			if strings.HasSuffix(call.path, "/dismiss") {
				c.exec("UPDATE kaisen_inbox SET kind = 'hang'")
			}
			if strings.HasSuffix(call.path, "/stop") || strings.HasSuffix(call.path, "/answer") {
				c.exec(`UPDATE kaisen_runs SET status = 'waiting', pending = '{"ask_id": "q", "results": []}'`)
			}
			if call.method == "DELETE" && strings.Contains(call.path, "/registry-logins/") {
				c.exec("INSERT INTO app_registry_logins (app_id, host, username, token_encrypted, created_at) VALUES (50, 'reg.example.com', 'me', ?, '2026-01-01 00:00:00')", c.seal("x"))
			}
			if strings.HasSuffix(call.path, "/wake") {
				c.exec("UPDATE apps SET sleeping = TRUE, status = 'sleeping' WHERE id = 50")
			}
			made := snapshot(t, c.db.RawForTests())
			c.db.Close()
			path := strings.TrimPrefix(c.api.cfg.DatabaseURL, "sqlite:///")
			c.api.cfg.DatabaseURL = "mysql://not-used" // for the platform's own backups
			file, err := os.ReadFile(path)             // copying it for each statement takes much less time than all of the above
			if err != nil {
				t.Fatal(err)
			}

			for n := 0; ; n++ { // 0 = no failure, to see that the call works at all
				if err := errors.Join(os.WriteFile(path, file, 0o600), os.RemoveAll(path+"-journal")); err != nil {
					t.Fatal(err)
				}
				before := maps.Clone(made)
				left := -1
				if n > 0 {
					left = n
				}
				db := storetest.Faulty(path, &left)
				c.connect(c.api.cfg, db)
				c.api.set.TTL = 0 // so that settings are read where a request needs them, which must not be inside a transaction
				w := c.do(call.method, call.path, call.body, as[call.as]...)
				reached := n == 0 || left <= 0
				left = -1
				after := snapshot(t, db.RawForTests())
				db.Close()

				if strings.Contains(w.Body.String(), "injected failure") || strings.Contains(w.Body.String(), "SELECT ") {
					t.Fatalf("statement %d: the error leaked: %s", n, w.Body)
				}
				// the first says that the old password still works, the second that nothing was started
				told := strings.HasSuffix(call.path, "/rotate-credentials") || strings.HasSuffix(call.path, "/runs")
				switch {
				case w.Code == call.status: // no failure, or one that is meant to be survivable
				case (w.Code == 500 || w.Code == 502 && told) && n > 0:
					if w.Header().Get("X-Content-Type-Options") == "" {
						t.Error("a 500 without the security headers")
					}
					if w.Header().Get("Set-Cookie") != "" {
						t.Errorf("statement %d: a failed request started a session", n)
					}
					for _, side := range sideTables {
						delete(before, side)
						delete(after, side)
					}
					if !maps.Equal(before, after) && !lateFailure(call.method, call.path, before, after) {
						t.Errorf("statement %d: a failed request changed the database: %v", n, changes(before, after))
					}
				default:
					t.Errorf("statement %d: status %d: %s", n, w.Code, w.Body)
				}
				if !reached {
					return
				}
			}
		})
	}
}

// lateFailure: these routes commit one complete change and then read it back, so a failure after the commit is a 500 with
// the change in place, as in the Python server. A torn change would touch only part of these tables.
func lateFailure(method, path string, before, after map[string]string) bool {
	whole := map[string][]string{
		"POST /auth/register":              {"project_members", "projects", "users"},
		"PATCH /auth/me":                   {"users"},
		"POST /api/keys":                   {"api_keys"},
		"POST /projects":                   {"project_members", "projects"},
		"PATCH /projects/3":                {"projects"},
		"PATCH /projects/3/members/2":      {"project_members"},
		"POST /projects/3/invites":         {"project_invites"},
		"POST /invites/open-invite/accept": {"project_invites", "project_members"},
		"PUT /admin/settings":              {"platform_settings"},

		"PATCH /admin/users/2":                   {"users"},
		"POST /admin/users/5/approve":            {"project_members", "projects", "users"},
		"POST /admin/users/2/suspend":            {"apps", "notification_outbox", "projects", "users"},
		"POST /admin/users/6/unsuspend":          {"apps", "projects", "users"},
		"POST /admin/users/2/promote":            {"users"},
		"POST /admin/users/7/demote":             {"users"},
		"POST /admin/users/2/api-keys/2/disable": {"api_keys"},
		"POST /admin/users/6/api-keys/3/enable":  {"api_keys"},
		"PATCH /admin/projects/3":                {"projects"},
		"POST /admin/projects/50/suspend":        {"apps", "projects"},
		"POST /admin/projects/60/unsuspend":      {"apps", "projects"},
		"POST /admin/projects/61/unsuspend":      {"apps", "projects"},

		"POST /apps":                  {"app_env_vars", "app_registry_logins", "apps"},
		"PATCH /apps/50":              {"app_env_vars", "app_registry_logins", "apps"},
		"PUT /apps/50/registry-login": {"app_registry_logins", "apps"},
		"DELETE /apps/50/registry-logins/reg.example.com": {"app_registry_logins", "apps"},
		"POST /apps/spec":                            {"app_env_vars", "apps"},
		"POST /apps/50/move":                         {"apps"},
		"PUT /apps/50/domain":                        {"apps"},
		"POST /apps/50/domain/verify":                {"apps"},
		"DELETE /apps/50/domain":                     {"apps"},
		"POST /apps/50/events/1/dismiss":             {"app_events"},
		"DELETE /apps/50/events/2/dismiss":           {"app_events"},
		"POST /apps/50/alerts/event/dismiss":         {"app_events"},
		"POST /apps/50/alerts/image_update/dismiss":  {"apps"},
		"POST /apps/50/restart":                      {"apps"},
		"POST /apps/50/check-image":                  {"apps"},
		"POST /apps/50/rollback":                     {"apps"},
		"POST /apps/50/storage/delete":               {"app_storage"},
		"POST /apps/50/runs":                         {"app_runs", "apps"},
		"POST /apps/50/sleep":                        {"app_runs", "apps"},
		"POST /apps/50/wake":                         {"apps"},
		"POST /apps/50/notifications":                {"notification_channels"},
		"POST /apps/50/deploy-hook":                  {"apps"},
		"POST /hooks/deploy/" + hookToken:            {"apps"},
		"POST /admin/apps/20/suspend":                {"apps", "notification_outbox"},
		"POST /admin/apps/50/suspend":                {"apps"},
		"POST /admin/apps/66/suspend":                {"apps"},
		"POST /admin/apps/50/unsuspend":              {"apps"},
		"PUT /admin/apps/50/platform-host":           {"apps"},
		"DELETE /admin/apps/50/platform-host":        {"apps"},
		"PUT /admin/apps/50/replicas":                {"app_events", "apps"},
		"PATCH /admin/apps/50/resources":             {"apps"},
		"POST /admin/db-servers":                     {"db_servers"},
		"PATCH /admin/db-servers/1":                  {"db_servers"},
		"PATCH /apps/50/backups":                     {"app_backup_config"},
		"PUT /admin/apps/50/backups":                 {"app_backup_config"},
		"POST /admin/platform-backups/1/download":    {"platform_backup_runs"},
		"POST /apps/50/backups/2/download":           {"backup_runs"},
		"POST /apps/50/backups/sets/1/download":      {"backup_runs"},
		"POST /admin/apps/50/backup-sets/1/download": {"backup_runs"},
		"PUT /projects/50/kaisen":                    {"kaisen_settings"},
		"PUT /projects/50/kaisen/members/2":          {"kaisen_member_limits"},
		"PUT /kaisen/builds/1/output":                {"kaisen_builds"},
		"PUT /kaisen/builds/1/instructions":          {"kaisen_builds"},
		"PUT /kaisen/builds/1/secrets/NEW":           {"kaisen_secrets"},
		"DELETE /kaisen/builds/1/secrets/TOKEN":      {"kaisen_secrets"},
		"POST /kaisen/builds/1/inbox/1/dismiss":      {"kaisen_inbox"},
		"PATCH /kaisen/builds/1/uploads/1":           {"kaisen_assets"},
		"POST /kaisen/builds/1/inbox/1/answer":       {"kaisen_builds", "kaisen_inbox", "kaisen_runs"},
		"POST /kaisen/builds/1/runs/1/stop":          {"kaisen_builds", "kaisen_inbox", "kaisen_runs"},
		"POST /kaisen/builds/1/runs/1/interrupt":     {"kaisen_builds", "kaisen_inbox", "kaisen_runs"},
		"POST /kaisen/builds/1/run":                  {"kaisen_assets", "kaisen_builds", "kaisen_runs", "kaisen_snapshots"},
		"POST /kaisen/builds/1/fork":                 {"kaisen_builds", "kaisen_files"},
		"POST /kaisen/builds/1/snapshots/1/restore":  {"kaisen_files", "kaisen_snapshots"}, // which uploads are gone is looked up last
	}[method+" "+path]
	changed := changes(before, after)
	// approving an account without a personal project creates that first; it is complete and harmless on its own
	fresh := strings.HasSuffix(path, "/approve") && slices.Equal(changed, []string{"project_members", "projects"})
	if strings.HasSuffix(path, "/rotate-credentials") {
		return slices.Equal(changed, []string{"app_databases", "apps"}) || slices.Equal(changed, []string{"app_storage", "apps"})
	}
	if path == "/kaisen/builds" { // started or not, with what it claims
		return slices.Equal(changed, []string{"kaisen_builds"}) || slices.Equal(changed, []string{"kaisen_builds", "kaisen_events", "kaisen_runs"})
	}
	if strings.HasSuffix(path, "/push") { // running, or done
		return slices.Equal(changed, []string{"kaisen_pushes"}) || slices.Equal(changed, []string{"kaisen_inbox", "kaisen_pushes"})
	}
	if strings.HasSuffix(path, "/deploy") { // the deployment, without or with the note about it
		all := map[string][]string{"/kaisen/builds/1/deploy": {"app_env_vars", "app_jobs", "apps", "kaisen_bundles"},
			"/kaisen/builds/2/deploy": {"app_env_vars", "apps", "kaisen_builds", "kaisen_bundles", "kaisen_files", "kaisen_inbox", "kaisen_secrets", "kaisen_snapshots"}}[path]
		return slices.Equal(changed, all) || slices.Equal(changed, append(slices.Clone(all), "kaisen_inbox"))
	}
	if strings.HasSuffix(path, "/feedback") { // a question or a change
		return slices.Equal(changed, []string{"kaisen_builds", "kaisen_runs"}) || slices.Equal(changed, []string{"kaisen_assets", "kaisen_builds", "kaisen_runs", "kaisen_snapshots"})
	}
	if strings.HasSuffix(path, "/runs") && slices.Equal(changed, []string{"app_runs"}) || strings.HasSuffix(path, "/sleep") && slices.Equal(changed, []string{"apps"}) {
		return true // before there was room for the run, and without an active one
	}
	if strings.Contains(path, "/jobs") { // syncing with the cluster notes that the app is to be rendered again
		return slices.Equal(changed, []string{"app_jobs"}) || slices.Equal(changed, []string{"app_jobs", "apps"})
	}
	return fresh || whole != nil && slices.Equal(changed, whole)
}

// changes are the names of the tables that differ.
func changes(before, after map[string]string) (out []string) {
	for _, m := range []map[string]string{before, after} { // an empty table has no entry
		for k := range m {
			if before[k] != after[k] && !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestStorageProviderWithoutAnObjectStore(t *testing.T) {
	c := start(t, map[string]string{"CLOUD_PROVIDER": "aws"})
	admin := c.signup("admin@example.com")
	c.want(500, c.do("GET", "/auth/me", "", "Cookie", admin))
	if _, err := config.Load(func(k string) string { return map[string]string{"CLOUD_PROVIDER": "nope"}[k] }); err == nil {
		t.Error("an unknown provider was accepted")
	}
}
