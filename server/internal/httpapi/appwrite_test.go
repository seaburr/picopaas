package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/registry/registrytest"
)

// What a form or a spec may contain, and what comes back, is compared with Python in TestReplay. Here is what one request
// after the other can't show.

// slowImages is a registry during whose answer something else happens.
type slowImages struct {
	registrytest.File
	hook func()
}

func (s slowImages) Inspect(ctx context.Context, ref string, l *registry.Login) (registry.Info, error) {
	s.hook()
	return knownImages.Inspect(ctx, ref, l)
}

func (s slowImages) Digest(ctx context.Context, ref string, l *registry.Login) (string, error) {
	i, err := s.Inspect(ctx, ref, l)
	return i.Digest, err
}

const newSpec = "apiVersion: picopaas/v1\nname: new\nimage: x\nport: 8080\n"

func specBody(doc string) string {
	b, _ := json.Marshal(map[string]any{"spec": doc, "project": "team-50"})
	return string(b)
}

func writers(t *testing.T, env map[string]string) (c *client, admin, two string) {
	all := map[string]string{"VOLUMES_ENABLED": "1", "MAX_APPS_PER_USER": "90"}
	for k, v := range env {
		all[k] = v
	}
	c, admin, two = apps(t, all)
	c.exec("UPDATE projects SET app_limit = 9 WHERE id = 50")
	return c, admin, two
}

// together sends requests at the same time and counts the answers by status.
func (c *client) together(calls ...func() *httptest.ResponseRecorder) map[int]int {
	c.t.Helper()
	var wg sync.WaitGroup
	codes := make([]int, len(calls))
	for i, call := range calls {
		wg.Go(func() { codes[i] = call().Code })
	}
	wg.Wait()
	out := map[int]int{}
	for _, code := range codes {
		out[code]++
	}
	return out
}

// TestCreateRaces: requests that arrive together can't get past a limit that they would each respect alone.
func TestCreateRaces(t *testing.T) {
	c, admin, two := writers(t, nil)
	post := func(path, body, as string) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder { return c.do("POST", path, body, "Cookie", as) }
	}
	live := "SELECT COUNT(*) FROM apps WHERE project_id = 50 AND deleted_at IS NULL"

	c.exec("UPDATE projects SET app_limit = 3 WHERE id = 50") // one is there
	app := `{"name":"n","image":"x","port":8080,"project_id":50}`
	got := c.together(post("/apps", app, two), post("/apps", app, admin), post("/apps", app, two), post("/apps", app, admin), post("/apps", app, two),
		post("/apps/spec", specBody(newSpec), two))
	if n := c.text(live); n != "3" || got[500] != 0 {
		t.Errorf("%s apps with a limit of 3, answers %v", n, got)
	}

	c.exec("DELETE FROM app_env_vars")
	c.exec("DELETE FROM apps WHERE id > 67")
	c.exec("UPDATE projects SET app_limit = 90 WHERE id = 50")
	same := post("/apps/spec", specBody(newSpec), two)
	got = c.together(same, same, same, same, same, same)
	if n := c.text(live + " AND name = 'new'"); n != "1" || got[200]+got[409] != 6 || got[200] == 0 {
		t.Errorf("the same spec at once made %s apps, answers %v", n, got)
	}

	// volumes are counted across projects, whoever adds them and however
	c.exec("INSERT INTO platform_settings (`key`, value, updated_at) VALUES ('volumes_max_total', '2', '2026-01-01 00:00:00')")
	c.api.set.TTL = 0
	c.exec("UPDATE users SET app_limit = 9")
	mine := `{"name":"v","image":"x","port":8080,"volume":{}}`
	grow := func() *httptest.ResponseRecorder { return c.do("PATCH", "/apps/50", `{"volume":{}}`, "Cookie", two) }
	got = c.together(post("/apps", mine, two), post("/apps", mine, admin), grow, post("/apps", mine, two), post("/apps", mine, admin), grow,
		post("/apps/spec", specBody(strings.Replace(newSpec, "new", "vol", 1)+"resources: {volume: {}}\n"), two))
	if n := c.text("SELECT COUNT(*) FROM apps WHERE volume_size_gi IS NOT NULL AND deleted_at IS NULL"); n != "2" || got[500] != 0 || got[409] == 0 {
		t.Errorf("%s volumes with room for 2, answers %v", n, got)
	}
}

// TestImageRaces: a registry may take seconds. What happens meanwhile counts, not what was true before.
func TestImageRaces(t *testing.T) {
	create := [3]string{"POST", "/apps", `{"name":"new","image":"y","port":8080,"project_id":50}`}
	update := [3]string{"PATCH", "/apps/50", `{"image":"y"}`}
	deploy := [3]string{"POST", "/apps/spec", specBody(newSpec)}
	again := [3]string{"POST", "/apps/spec", specBody(strings.Replace(newSpec, "name: new", "name: a", 1))}
	for _, tt := range []struct {
		call [3]string
		sql  string
		want int
	}{
		{create, "UPDATE projects SET status = 'suspended' WHERE id = 50", 403},
		{create, "UPDATE projects SET deleted_at = '2026-01-01 00:00:00' WHERE id = 50", 404},
		{create, "DELETE FROM project_members WHERE project_id = 50 AND user_id = 2", 404},
		{create, "UPDATE projects SET app_limit = 1 WHERE id = 50", 403},
		{deploy, "UPDATE projects SET status = 'suspended' WHERE id = 50", 403},
		{deploy, "DELETE FROM project_members WHERE project_id = 50 AND user_id = 2", 404},
		{deploy, "UPDATE apps SET name = 'new' WHERE id = 50", 409},
		{update, "UPDATE apps SET status = 'suspended', suspended_via = 'admin' WHERE id = 50", 403},
		{update, "UPDATE apps SET deleted_at = '2026-01-01 00:00:00' WHERE id = 50", 404},
		{again, "UPDATE apps SET status = 'suspended', suspended_via = 'admin' WHERE id = 50", 403},
		{again, "UPDATE apps SET deleted_at = '2026-01-01 00:00:00' WHERE id = 50", 404},
		{again, "UPDATE apps SET want_db = TRUE WHERE id = 50", 422},
	} {
		c, _, two := writers(t, nil)
		c.exec("UPDATE apps SET image_digest = 'before' WHERE id = 50")
		n := c.text("SELECT COUNT(*) FROM apps")
		c.api.work.Images = slowImages{hook: func() { c.exec(tt.sql) }}
		w := c.do(tt.call[0], tt.call[1], tt.call[2], "Cookie", two)
		if w.Code != tt.want {
			t.Errorf("%v during %s: status %d: %s", tt.call, tt.sql, w.Code, w.Body)
		}
		if c.text("SELECT COUNT(*) FROM apps") != n || c.text("SELECT image_digest FROM apps WHERE id = 50") != "before" {
			t.Errorf("%v during %s changed something", tt.call, tt.sql)
		}
		if strings.Contains(tt.sql, "suspended_via") && c.text("SELECT status FROM apps WHERE id = 50") != "suspended" {
			t.Errorf("%v started a suspended app", tt.call)
		}
	}
}

// TestUpdatesDoNotUndoEachOther: a change that waited for the registry keeps what others changed in the meantime.
func TestUpdatesDoNotUndoEachOther(t *testing.T) {
	c, _, two := writers(t, nil)
	c.api.work.Images = slowImages{hook: func() {
		c.exec("UPDATE apps SET name = 'renamed', port = 9000, custom_domain_status = 'active', replicas = 2 WHERE id = 50")
	}}
	c.want(200, c.do("PATCH", "/apps/50", `{"image":"y","allow_sensitive_paths":true}`, "Cookie", two))
	if got := c.text("SELECT CONCAT(name, ' ', port, ' ', custom_domain_status, ' ', replicas, ' ', image, ' ', status) FROM apps WHERE id = 50"); got != "renamed 9000 active 2 y pending" {
		t.Error(got)
	}
}

// TestSecretsSurviveTheForm: the form shows a secret as a mask and sends that back, and the value stays what it was.
func TestSecretsSurviveTheForm(t *testing.T) {
	c, _, two := writers(t, nil)
	stored := func(key string) string {
		token := c.text("SELECT value_encrypted FROM app_env_vars WHERE app_id = 50 AND `key` = ?", key)
		if strings.Contains(token, "not-the-token") {
			t.Fatal("stored in the clear")
		}
		v, err := c.api.secrets.Decrypt(token)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	patch := func(env string) string {
		w := c.want(200, c.do("PATCH", "/apps/50", `{"env":[`+env+`]}`, "Cookie", two))
		if strings.Contains(w.Body.String(), "not-the-token") {
			t.Errorf("the answer shows a secret: %s", w.Body)
		}
		status := c.text("SELECT status FROM apps WHERE id = 50")
		c.exec("UPDATE apps SET status = 'running' WHERE id = 50")
		return status
	}
	const plain = `{"key":"PLAIN","value":"x"}`
	hidden := `{"key":"TOKEN","value":"` + masked + `","is_secret":true}`
	for _, step := range []struct{ env, status, value string }{
		{`{"key":"TOKEN","value":"not-the-token","is_secret":true},` + plain, "pending", "not-the-token"},
		{hidden + "," + plain, "running", "not-the-token"}, // nothing new, no restart
		{plain + "," + hidden, "running", "not-the-token"}, // the order says nothing
		{hidden, "pending", "not-the-token"},               // PLAIN is gone
		{`{"key":"TOKEN","value":"` + masked + `"}`, "pending", masked},
		{hidden, "pending", masked}, // no secret by that name any more, so this is a value like any other
	} {
		if got := patch(step.env); got != step.status || stored("TOKEN") != step.value {
			t.Errorf("%s: %s, stored %q", step.env, got, stored("TOKEN"))
		}
	}
	c.exec("UPDATE app_env_vars SET value_encrypted = 'broken' WHERE app_id = 50")
	if got := patch(hidden); got != "running" || c.text("SELECT value_encrypted FROM app_env_vars WHERE app_id = 50") != "broken" {
		t.Errorf("a value that can't be read: %s", got)
	}
}

// Every app gets a hostname of its own that can be a DNS label, and the audit log says who made it.
func TestCreatedApps(t *testing.T) {
	c, _, two := writers(t, nil)
	c.exec("UPDATE projects SET app_limit = 90 WHERE id = 50")
	seen := map[string]bool{}
	for i := range 20 {
		var made struct {
			ID       int
			Hostname string
		}
		w := c.want(201, c.do("POST", "/apps", fmt.Sprintf(`{"name":"n%d","image":"x","port":8080,"project_id":50}`, i), "Cookie", two))
		if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil {
			t.Fatal(err)
		}
		name := c.text("SELECT hostname FROM apps WHERE id = ?", made.ID)
		if seen[name] || !regexp.MustCompile(`^[a-z]+-[a-z]+-[a-z0-9]{7}$`).MatchString(name) || len(name) > 63 {
			t.Errorf("hostname %q", name)
		}
		seen[name] = true
		if got := c.text("SELECT detail FROM audit_log WHERE action = 'app.create' AND target_id = ?", fmt.Sprint(made.ID)); got != fmt.Sprintf("name=n%d project=50", i) {
			t.Error(got)
		}
	}
}

// Two apps that get the same hostname at the same moment: the index refuses the second, and its owner can try again.
func TestHostnameTaken(t *testing.T) {
	c, _, two := writers(t, nil)
	c.exec("UPDATE apps SET name = 'b' WHERE id = 67")
	c.exec("CREATE UNIQUE INDEX one_name ON apps (project_id, name)") // stands in for the one on hostname, which can't be hit on purpose
	w := c.want(409, c.do("POST", "/apps", `{"name":"a","image":"x","port":8080,"project_id":50}`, "Cookie", two))
	if !strings.Contains(w.Body.String(), "Try again in a moment") {
		t.Error(w.Body)
	}
}

func TestVolumesSwitchedOff(t *testing.T) {
	c, _, two := writers(t, map[string]string{"VOLUMES_ENABLED": "0"})
	c.want(422, c.do("PATCH", "/apps/50", `{"volume":{}}`, "Cookie", two))
	c.want(422, c.do("POST", "/apps", `{"name":"v","image":"x","port":8080,"project_id":50,"volume":{}}`, "Cookie", two))
	c.exec("UPDATE apps SET replicas = 2 WHERE id = 50")
	c.api.cfg.VolumesEnabled = true
	c.want(409, c.do("PATCH", "/apps/50", `{"volume":{}}`, "Cookie", two)) // a volume is attached to one pod only
}
