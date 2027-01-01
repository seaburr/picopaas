package httpapi

import (
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/kaisen"
)

// A build that moves out takes nothing from its app, can't be changed any more, and comes back until the app has its own image.
func TestMovingOut(t *testing.T) {
	c, two, _ := builders(t, nil)
	c.exec("UPDATE apps SET image = 'reg.example.com/kaisen-runtime:0' WHERE id = 50")
	c.exec("DELETE FROM app_image_history WHERE app_id = 50")
	c.exec("DELETE FROM app_jobs WHERE app_id = 50")
	c.exec("INSERT INTO app_jobs (app_id, name, schedule, command, enabled, pending_delete, source, created_at) VALUES (50, 'clean', '0 3 * * *', '[\"true\"]', TRUE, FALSE, 'kaisen', '2026-01-01 00:00:00')")
	c.exec("UPDATE kaisen_files SET content = ? WHERE path = 'kaisen.json'", `{"runtime": "static", "health": "/up", "jobs": [{"name": "clean", "schedule": "0 3 * * *", "command": ["true"]}]}`)
	post := func(path string, status int) string {
		t.Helper()
		return c.want(status, c.do("POST", "/kaisen/builds/1/"+path, "", "Cookie", two)).Body.String()
	}
	job := func() string { return c.text("SELECT source FROM app_jobs WHERE app_id = 50") }
	before := c.text("SELECT status FROM apps WHERE id = 50")

	c.exec("UPDATE kaisen_runs SET status = 'running'")
	if s := post("move-out", 409); !strings.Contains(s, "Stop the run first") {
		t.Error(s)
	}
	c.exec("UPDATE kaisen_runs SET status = 'done'")
	if s := post("move-out", 200); !strings.Contains(s, `"moved":{"reason":"by_hand"`) || job() != "user" {
		t.Error(s, job())
	}
	if c.count("SELECT COUNT(*) FROM apps WHERE id = 50 AND kaisen_build_id IS NULL AND deleted_at IS NULL") != 1 || c.text("SELECT status FROM apps WHERE id = 50") != before || c.count("SELECT COUNT(*) FROM kaisen_bundles") != 1 {
		t.Error("the app isn't as it was")
	}
	for _, path := range []string{"run", "deploy", "push", "move-out", "snapshots/1/restore"} {
		if s := post(path, 409); !strings.Contains(s, kaisen.ReadOnly) {
			t.Error(path, s)
		}
	}
	if s := c.want(200, c.do("GET", "/apps/50/moved", "", "Cookie", two)).Body.String(); !strings.Contains(s, `"build_id":1`) || !strings.Contains(s, `"health_path":"/up"`) {
		t.Error(s)
	}
	if s := post("check", 200); s != `{"moved":true}` {
		t.Error(s)
	}
	if post("return", 200); job() != "kaisen" || c.text("SELECT status FROM kaisen_builds WHERE id = 1") != "done" || c.count("SELECT COUNT(*) FROM apps WHERE id = 50 AND kaisen_build_id = 1") != 1 {
		t.Error("it isn't back", job())
	}
	post("return", 409)
	c.want(404, c.do("GET", "/apps/50/moved", "", "Cookie", two))

	post("move-out", 200)
	c.exec("UPDATE apps SET project_id = (SELECT MIN(project_id) FROM project_members WHERE user_id = 2 AND project_id <> 50) WHERE id = 50")
	if s := c.want(200, c.do("GET", "/apps/50/moved", "", "Cookie", two)).Body.String(); strings.Contains(s, "me/app") || strings.Contains(s, "tea") || !strings.Contains(s, `"build_id":null`) {
		t.Error("another project sees " + s)
	}
	c.exec("UPDATE apps SET project_id = 50 WHERE id = 50")
	c.exec("INSERT INTO app_image_history (app_id, digest, image_ref, created_at) VALUES (50, 'sha256:1', 'ghcr.io/me/app:1', '2026-01-01 00:00:00')")
	if s := post("return", 409); !strings.Contains(s, "its own image now") {
		t.Error(s)
	}
	if got := c.count("SELECT COUNT(*) FROM audit_log WHERE action IN ('kaisen.move_out', 'kaisen.return')"); got != 3 {
		t.Error("audited", got)
	}
}

// An app downloads its code each time it starts, so a build that is deleted without it leaves that.
func TestDeletedBuildLeavesTheCode(t *testing.T) {
	for _, moved := range []bool{false, true} {
		c, two, _ := builders(t, nil)
		if moved {
			c.want(200, c.do("POST", "/kaisen/builds/1/move-out", "", "Cookie", two))
		}
		c.want(204, c.do("DELETE", "/kaisen/builds/1", "", "Cookie", two))
		if c.count("SELECT COUNT(*) FROM kaisen_bundles") != 1 || c.count("SELECT COUNT(*) FROM kaisen_files") != 0 {
			t.Error(moved, "the app has no code, or the files are still there")
		}
		if s := c.want(200, c.do("GET", "/apps/50/moved", "", "Cookie", two)).Body.String(); !strings.Contains(s, `"build_id":null`) {
			t.Error(s)
		}
		c.building()
		c.want(204, c.do("DELETE", "/kaisen/builds/1?delete_app=true", "", "Cookie", two))
		if c.count("SELECT COUNT(*) FROM kaisen_bundles") != 0 {
			t.Error("the code stays without an app")
		}
	}
}

// What such an app serves can still be taken down, and the app stopped with it.
func TestTakedownAfterTheBuild(t *testing.T) {
	for _, moved := range []bool{false, true} {
		c, admin, two := writers(t, nil)
		c.deployed()
		c.building()
		if moved {
			c.want(200, c.do("POST", "/kaisen/builds/1/move-out", "", "Cookie", two))
		}
		c.want(204, c.do("DELETE", "/kaisen/builds/1", "", "Cookie", two))
		if c.count("SELECT COUNT(*) FROM kaisen_assets") != 1 || c.text("SELECT kind FROM kaisen_assets") != "asset" {
			t.Error(moved, "only what the bundle holds should stay")
		}
		c.want(200, c.do("DELETE", "/admin/kaisen/builds/1/uploads/1?reason=x&suspend_app=1", "", "Cookie", admin))
		if c.count("SELECT COUNT(*) FROM kaisen_bundles") != 0 || c.count("SELECT COUNT(*) FROM kaisen_assets") != 0 || c.count("SELECT COUNT(*) FROM kaisen_upload_blocklist") == 0 || c.text("SELECT status FROM apps WHERE id = 50") != "suspended" {
			t.Error(moved, "not taken down")
		}
	}
}

func TestLooks(t *testing.T) {
	var l looks
	now := time.Now()
	if !l.due(1, now) || l.due(1, now.Add(lookEvery-time.Second)) || !l.due(2, now) || !l.due(1, now.Add(lookEvery)) {
		t.Error("a build's branch is looked at every ten minutes")
	}
}
