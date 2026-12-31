package httpapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/store"
)

// deployable is build 2 with a page and no app yet.
func deployable(t *testing.T) (c *client, two string) {
	c, two, _ = builders(t, nil)
	c.exec("UPDATE projects SET app_limit = 9 WHERE id = 50")
	c.exec("INSERT INTO kaisen_files (build_id, path, content, size) VALUES (2, 'index.html', '<h1>Hi</h1>', 11)")
	return c, two
}

func (c *client) deploy(two string) *httptest.ResponseRecorder {
	return c.do("POST", "/kaisen/builds/2/deploy", "", "Cookie", two)
}

// envValue is a variable of build 2's app in the clear.
func (c *client) appEnv(key string) string {
	c.t.Helper()
	v, err := c.api.secrets.Decrypt(c.text("SELECT value_encrypted FROM app_env_vars WHERE `key` = ? AND app_id = (SELECT app_id FROM kaisen_builds WHERE id = 2)", key))
	if err != nil {
		c.t.Fatal(err)
	}
	return v
}

// Pressed often and at once, there's one app, and its address opens the newest bundle.
func TestDeployTogether(t *testing.T) {
	c, two := deployable(t)
	var all sync.WaitGroup
	seen := make([]*httptest.ResponseRecorder, 6)
	for i := range seen {
		all.Go(func() { seen[i] = c.deploy(two) })
	}
	all.Wait()
	for _, w := range seen {
		if w.Code != 200 {
			t.Errorf("%d %s", w.Code, w.Body)
		}
	}
	if n := c.text("SELECT COUNT(*) FROM apps WHERE kaisen_build_id = 2"); n != "1" {
		t.Errorf("%s apps", n)
	}
	c.want(200, c.do("GET", strings.TrimPrefix(c.appEnv("KAISEN_BUNDLE_URL"), c.api.cfg.PublicURL), ""))
}

// The run that ends a build deploys only what is new. Port of test_auto_redeploy_unchanged_keeps_live_bundle_url and its neighbors.
func TestDeployAgain(t *testing.T) {
	c, two := deployable(t)
	c.want(200, c.deploy(two))
	ctx := context.Background()
	again := func(force bool) (changed bool, address string) {
		t.Helper()
		b, err := kaisen.BuildByID(ctx, c.db, 2)
		if err == nil {
			_, changed, err = c.api.deployBuild(ctx, b, force)
		}
		if err != nil {
			t.Fatal(err)
		}
		return changed, c.appEnv("KAISEN_BUNDLE_URL")
	}
	first := c.appEnv("KAISEN_BUNDLE_URL")
	open := func(address string, status int) {
		t.Helper()
		c.want(status, c.do("GET", strings.TrimPrefix(address, c.api.cfg.PublicURL), ""))
	}
	c.exec("INSERT INTO kaisen_inbox (build_id, kind, text, status, created_at) VALUES (2, 'deploy', 'It failed.', 'open', '2026-01-01 00:00:00')")
	if changed, now := again(false); changed || now != first {
		t.Errorf("deployed though nothing is new: %v", changed)
	}
	if n := c.text("SELECT COUNT(*) FROM kaisen_inbox WHERE build_id = 2 AND status = 'open'"); n != "0" {
		t.Error("the old notice is still open")
	}
	open(first, 200)
	for name, change := range map[string]func(){
		"a new file": func() { c.exec("UPDATE kaisen_files SET content = 'new' WHERE build_id = 2") },
		"a new secret": func() {
			c.exec("INSERT INTO kaisen_secrets (build_id, name, value_enc, updated_at) VALUES (2, 'PIN', ?, '2026-01-01 00:00:00')", c.seal("not-the-password"))
		},
		"a new resource": func() {
			c.exec(`INSERT INTO kaisen_files (build_id, path, content, size) VALUES (2, 'kaisen.json', '{"runtime": "static"}', 1)`)
		},
		"an address in public": func() { c.exec("UPDATE app_env_vars SET is_secret = FALSE WHERE `key` = 'KAISEN_BUNDLE_URL'") },
		"errors reported":      func() { c.exec("UPDATE kaisen_builds SET browser_errors = TRUE WHERE id = 2") },
	} {
		before := c.appEnv("KAISEN_BUNDLE_URL")
		change()
		changed, now := again(false)
		if !changed || now == before {
			t.Errorf("%s: not deployed", name)
		}
		if changed, _ := again(false); changed {
			t.Errorf("%s: deployed twice", name)
		}
		open(before, 404)
		open(now, 200)
	}
	if changed, _ := again(true); !changed {
		t.Error("not deployed when forced to")
	}
}

// Nothing is decided before the locks: what changes while the registry answers counts.
func TestDeployWhileThingsChange(t *testing.T) {
	const volume = `INSERT INTO kaisen_files (build_id, path, content, size) VALUES (2, 'kaisen.json', '{"runtime": "node", "volume": {}}', 1)`
	for change, want := range map[string]struct {
		status int
		text   string
	}{
		"UPDATE projects SET status = 'suspended' WHERE id = 50":                   {403, "This project was suspended by an administrator"},
		"UPDATE projects SET deleted_at = '2026-01-01 00:00:00' WHERE id = 50":     {422, "The project this build belongs to was deleted."},
		"UPDATE kaisen_builds SET deleted_at = '2026-01-01 00:00:00' WHERE id = 2": {404, "This build was deleted."},
		"DELETE FROM project_members WHERE project_id = 50 AND user_id = 2":        {404, "We can't find a project with the slug"},
		"UPDATE apps SET kaisen_build_id = 2 WHERE id = 50":                        {200, ""},
		"INSERT INTO apps (owner_id, project_id, name, hostname, image, port, want_db, want_storage, status, created_at) VALUES (2, 50, 'blank', 'h', 'x', 80, FALSE, FALSE, 'running', '2026-01-01 00:00:00')": {409, "already has an app named blank"},
		volume: {200, ""},
	} {
		c, two := deployable(t)
		c.api.cfg.VolumesEnabled = true
		var once sync.Once
		c.api.work.Images = slowImages{knownImages, func() { once.Do(func() { c.exec(change) }) }}
		before := c.text("SELECT COUNT(*) FROM kaisen_bundles")
		w := c.deploy(two)
		if w.Code != want.status || !strings.Contains(w.Body.String(), want.text) {
			t.Errorf("%s: %d %s", change, w.Code, w.Body)
		}
		if w.Code != 200 && c.text("SELECT COUNT(*) FROM kaisen_bundles") != before {
			t.Errorf("%s: a bundle is left", change)
		}
	}
}

// The live preview keeps its bundle when a deployment fails at the end.
func TestDeployThatFailsKeepsTheOldOne(t *testing.T) {
	c, two := deployable(t)
	c.want(200, c.deploy(two))
	was := c.appEnv("KAISEN_BUNDLE_URL")
	c.exec("UPDATE kaisen_files SET content = 'new' WHERE build_id = 2")
	c.api.cfg.KaisenRuntime = "reg.example.com/missing:1"
	if w := c.want(422, c.deploy(two)); !strings.Contains(w.Body.String(), "Couldn't find that image") {
		t.Error(w.Body)
	}
	c.want(200, c.do("GET", strings.TrimPrefix(was, c.api.cfg.PublicURL), ""))
	c.api.cfg.KaisenRuntime = ""
	if w := c.want(409, c.deploy(two)); !strings.Contains(w.Body.String(), "Previews are not available yet") {
		t.Error(w.Body)
	}
}

func TestDeployEmoji(t *testing.T) {
	c, two := deployable(t)
	c.exec("UPDATE kaisen_builds SET name = ? WHERE id = 2", "Tea 🍵")
	c.want(200, c.deploy(two))
	app := c.text("SELECT app_id FROM kaisen_builds WHERE id = 2")
	const color = "🍵 \"red\" \\ \u2028\n: #"
	c.exec("INSERT INTO app_env_vars (app_id, `key`, value_encrypted, is_secret) VALUES ("+app+", 'COLOR', ?, FALSE)", c.seal(color))
	c.want(200, c.deploy(two))
	if name, got := c.text("SELECT name FROM apps WHERE id = "+app), c.appEnv("COLOR"); name != "Tea 🍵" || got != color {
		t.Errorf("%q %q", name, got)
	}
}

// Lists read an upload's size and name, never its bytes: a build may have megabytes of them.
func TestUploadListsLeaveDataAlone(t *testing.T) {
	c, two, _ := builders(t, nil)
	c.exec("UPDATE kaisen_assets SET size = 5")
	if err := c.db.Tx(context.Background(), func(tx *store.Tx) error {
		as, err := kaisen.Assets(context.Background(), tx, 1)
		if len(as) != 2 || as[0].Data != nil {
			t.Errorf("%v", as)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c.want(200, c.do("GET", uploadsHere, "", "Cookie", two))
}
