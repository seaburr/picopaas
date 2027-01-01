package httpapi

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// SQL injection against the running API, on whichever database the tests use. TestQueriesAreConstant in the store package
// is the reason this should never find anything.

const slept = 2 * time.Second // the payloads sleep for 3

var payloads = []string{
	`' OR '1'='1`, `' OR 1=1 -- `, `" OR ""="`, "` OR 1=1 -- ", `') OR ('1'='1`, `%' OR '1'='1' -- `, `1 OR 1=1`, `1) OR (1=1`, `\' OR 1=1 -- `, `\`, `'`, `''`,
	`'; UPDATE users SET role = 'platform_admin'; -- `, `1; UPDATE users SET role = 'platform_admin'`, `'; DROP TABLE api_keys; -- `,
	`' UNION SELECT password_hash FROM users -- `, `-1 UNION SELECT 1,2,3`,
	`' OR SLEEP(3) -- `, `1 OR SLEEP(3)`, `'; SELECT pg_sleep(3); -- `, `' || pg_sleep(3) || '`, `' OR 1 = (SELECT COUNT(*) FROM pg_sleep(3)) -- `,
	`?`, `$1`, `$$; SELECT 1; $$`, "/*", `{{7*7}}`, "a\x00b", "\x1a", "ʼ OR 1=1", "＇ OR 1=1", "%", "_", "|",
}

// bodies are requests that work, one for each route with a body. Every string and every name in them is attacked in turn.
var bodies = map[string]string{
	"POST /auth/register":                                   `{"email":"new@example.com","password":"not-the-password","accept_terms":true}`,
	"POST /auth/login":                                      `{"email":"admin@example.com","password":"not-the-password"}`,
	"PATCH /auth/me":                                        `{"timezone":"Europe/Paris","theme":"light","onboarding_dismissed":true}`,
	"POST /auth/change-password":                            `{"current_password":"not-the-password","new_password":"not-the-password"}`,
	"POST /api/keys":                                        `{"name":"ci","scope":"read"}`,
	"POST /projects":                                        `{"name":"New"}`,
	"PATCH /projects/{project_id}":                          `{"name":"Other"}`,
	"PUT /admin/banner":                                     `{"enabled":true,"level":"info","text":"**Hi** There"}`,
	"PUT /admin/settings":                                   `{"settings":{"abuse_contact_email":"abuse@example.com","max_replicas":4}}`,
	"POST /root/admin-reset":                                `{"email":"admin@example.com"}`,
	"PATCH /admin/users/{user_id}":                          `{"app_limit":3}`,
	"POST /projects/{project_id}/invites":                   `{"email":"x@example.com","role":"member"}`,
	"PATCH /projects/{project_id}/members/{user_id}":        `{"role":"member"}`,
	"POST /admin/users/{user_id}/suspend":                   `{"reason":"x"}`,
	"POST /admin/users/{user_id}/suspend-all":               `{"reason":"x"}`,
	"POST /admin/users/{user_id}/api-keys/{key_id}/disable": `{"reason":"x"}`,
	"PATCH /admin/projects/{project_id}":                    `{"app_limit":2}`,
	"PUT /admin/projects/{project_id}/features":             `{"kaisen_uploads":true}`,
	"POST /admin/projects/{project_id}/suspend":             `{"reason":"x"}`,
	"POST /apps": `{"registry_login":{"username":"me","token":"not-the-password"},"name":"new","image":"reg.example.com/app:1","port":8080,"want_db":true,"db_engine":"mysql","want_storage":true,"health_check_path":"/up",` +
		`"env":[{"key":"A","value":"x","is_secret":true}],"volume":{"size_gi":1,"mount_path":"/srv"},"resources":{"cpu_limit_m":100},"project_id":50}`,
	"PATCH /apps/{app_id}": `{"registry_login":{"username":"me","token":"not-the-password"},"name":"b","image":"reg.example.com/app:1","env":[{"key":"A","value":"x"}],"health_check_path":"/up","volume":{"size_gi":1,"mount_path":"/srv"},"resources":{"cpu_limit_m":null}}`,
	"POST /apps/spec": `{"spec":"apiVersion: picopaas/v1\nname: new\nimage: reg.example.com/app:1\nport: 8080\nresources: {volume: {}, cpuM: 100}\nsecrets: [TOKEN]\n",` +
		`"secrets":{"TOKEN":"not-the-token"},"project":"team-50"}`,
	"POST /apps/{app_id}/rotate-credentials":          `{"target":"db"}`,
	"POST /apps/{app_id}/rollback":                    `{"digest":"sha256:old"}`,
	"POST /apps/{app_id}/storage/presign":             `{"method":"PUT","key":"a","content_length":5,"expires_seconds":60}`,
	"POST /apps/{app_id}/storage/delete":              `{"prefix":"a/"}`,
	"POST /apps/{app_id}/move":                        `{"project_id":2}`,
	"PUT /apps/{app_id}/registry-login":               `{"username":"me","token":"not-the-password"}`,
	"PUT /apps/{app_id}/domain":                       `{"host":"blog.example.net"}`,
	"POST /admin/apps/{app_id}/suspend":               `{"reason":"x"}`,
	"PUT /admin/apps/{app_id}/platform-host":          `{"subdomain":"blog"}`,
	"PUT /admin/apps/{app_id}/replicas":               `{"replicas":2}`,
	"POST /apps/{app_id}/jobs":                        `{"name":"new","schedule":"5 4 * * *","command":["sh","-c","x"],"enabled":true}`,
	"PATCH /apps/{app_id}/jobs/{job_id}":              `{"schedule":"5 4 * * *","command":["true"],"enabled":false}`,
	"POST /apps/{app_id}/runs":                        `{"command":["sh","-c","x"],"timeout_seconds":60}`,
	"POST /apps/{app_id}/notifications":               `{"kind":"webhook","name":"new","url":"https://hooks.example.com/x","events":["crash"],"enabled":true}`,
	"PATCH /apps/{app_id}/notifications/{channel_id}": `{"name":"other","url":"https://hooks.example.com/y","events":["oom"],"enabled":true}`,
	"POST /hooks/deploy/{token}":                      `{"tag":"2"}`,
	"POST /hooks/deploy":                              `{"digest":"sha256:x"}`,
	"POST /admin/db-servers":                          `{"name":"new","host":"db2","port":3307,"engine":"mysql","flavor":"self-managed","admin_user":"root","admin_password":"not-the-password","max_databases":5,"ca_cert":""}`,
	"PATCH /admin/db-servers/{server_id}":             `{"status":"active","flavor":"self-managed","max_databases":9,"admin_password":"not-the-password-2","ca_cert":null}`,
	"POST /apps/{app_id}/backups":                     `{"kinds":["db","bucket"]}`,
	"PATCH /apps/{app_id}/backups":                    `{"enabled":true,"schedule":"weekly"}`,
	"POST /apps/{app_id}/backups/{run_id}/restore":    `{"confirm":"a"}`,
	"PUT /admin/apps/{app_id}/backups":                `{"admin_disabled":true,"reason":"x","max_bytes":2000000}`,
	"POST /admin/backups/{run_id}/restore":            `{"target_app_id":50,"overwrite_source":true}`,
	"POST /admin/platform-backups/{run_id}/download":  `{"password":"not-the-password"}`,
	"PATCH /admin/apps/{app_id}/resources":            `{"cpu_limit_m":300,"mem_limit_mi":400,"egress_mbit":null}`,
	"PUT /projects/{project_id}/kaisen": `{"model":"claude-haiku-5-5","effort":"low","cap_run":1,"anthropic_key":"not-a-real-key","github_token":"not-a-token","web_access":false,"web_allowed_domains":["docs.example.com"],` +
		`"reviewer":"off","reviewer_model":"claude-haiku-5-5","package_steward":"off","plan_first":false,"instructions":"Be kind."}`,
	"PUT /projects/{project_id}/kaisen/members/{user_id}": `{"cap_day":1,"cap_build":null}`,
	"POST /kaisen/builds":                                   `{"project_id":50,"name":"New","brief":"A page.","start":true,"plan_first":false,"improve_ids":[1],"output":{"mode":"github","repo":"a/b","branch":"main","auth":"build","github_token":"not-a-token"}}`,
	"POST /kaisen/builds/{build_id}/fork":                   `{"name":"Copy","snapshot_id":1}`,
	"POST /kaisen/builds/{build_id}/feedback":               `{"text":"More.","mode":"build"}`,
	"POST /kaisen/builds/{build_id}/inbox/{item_id}/answer": `{"text":"Red."}`,
	"PUT /kaisen/builds/{build_id}/instructions":            `{"text":"Be brief."}`,
	"PUT /kaisen/builds/{build_id}/secrets/{name}":          `{"value":"not-the-password"}`,
	"PUT /kaisen/builds/{build_id}/output":                  `{"mode":"github","repo":"a/b","branch":"main","push_on_finish":true,"open_pr":false,"auth":"build","github_token":"not-a-token"}`,
	"PUT /kaisen/builds/{build_id}/browser-errors":          `{"enabled":true}`,
	"POST /kaisen/builds/{build_id}/uploads":                "a text", // any bytes will do for these two
	"PUT /kaisen/builds/{build_id}/uploads/{upload_id}":     "a text",
	"PATCH /kaisen/builds/{build_id}/uploads/{upload_id}":   `{"description":"A logo"}`,
	"PUT /admin/projects/{project_id}/kaisen-uploads":       `{"enabled":true}`,
	"POST /kaisen/improve-brief":                            `{"project_id":50,"brief":"Tea."}`,
}

// queries are the query parameters each route reads.
var queries = map[string][]string{
	"GET /apps":                                                  {"project_id"},
	"GET /admin/projects":                                        {"q", "limit", "offset", "include_personal"},
	"GET /admin/audit":                                           {"limit"},
	"GET /admin/audit/export":                                    {"format"},
	"POST /admin/users/{user_id}/suspend-all":                    {"dry_run"},
	"GET /apps/{app_id}/logs":                                    {"tail", "pod"},
	"GET /apps/{app_id}/pods/{pod}/events":                       {"format"},
	"GET /apps/{app_id}/jobs/{job_id}/logs":                      {"tail"},
	"GET /apps/{app_id}/runs/{run_id}/logs":                      {"tail"},
	"GET /admin/security-alerts":                                 {"status"},
	"GET /admin/health/backups":                                  {"days"},
	"GET /admin/abuse/apps":                                      {"status"},
	"GET /projects/{project_id}/kaisen/spend":                    {"window"},
	"GET /kaisen/spend":                                          {"project_id"},
	"GET /kaisen/builds":                                         {"project_id"},
	"DELETE /kaisen/builds/{build_id}":                           {"delete_app"},
	"POST /kaisen/builds/{build_id}/uploads":                     {"kind", "description", "filename"},
	"PUT /kaisen/builds/{build_id}/uploads/{upload_id}":          {"description", "filename"},
	"GET /admin/kaisen/uploads":                                  {"sha256", "build_id", "limit"},
	"DELETE /admin/kaisen/builds/{build_id}/uploads/{upload_id}": {"reason", "suspend_app"},
	"GET /admin/health/logs":                                     {"namespace", "pod", "container", "tail", "since_seconds", "previous"},
	"GET /admin/health/logs/download":                            {"namespace", "pod", "container", "tail", "since_seconds", "previous"},
}

const oneLog = "namespace=traefik&pod=t-0&container=traefik"

// needed are the query parameters without which a route does nothing. A later one of the same name counts.
var needed = map[string]string{"GET /admin/health/logs": oneLog + "&", "GET /admin/health/logs/download": oneLog + "&",
	"POST /kaisen/builds/{build_id}/uploads": "kind=reference&filename=a.txt&", "DELETE /admin/kaisen/builds/{build_id}/uploads/{upload_id}": "reason=x&"}

var ids = map[string]string{"{app_id}": "50", "{project_id}": "50", "{user_id}": "2", "{key_id}": "2", "{invite_id}": "1", "{token}": hookToken, "{job_id}": "1", "{run_id}": "1", "{channel_id}": "2", "{event_id}": "1", "{kind}": "event", "{pod}": "web", "{alert_id}": "1", "{server_id}": "1", "{set_id}": "1", "{export_id}": "3",
	"{build_id}": "1", "{item_id}": "1", "{snapshot_id}": "1", "{upload_id}": "1", "{push_id}": "1", "{what}": "github", "{name}": "TOKEN", "{path:path}": "index.html"}

func fillPath(path string) string {
	for k, v := range ids {
		path = strings.ReplaceAll(path, k, v)
	}
	return path
}

// attacked returns body once for each of its strings and names, with that one replaced.
func attacked(t testing.TB, body, payload string) (out []string) {
	t.Helper()
	var walk func(v any, set func(any))
	var doc any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	emit := func() {
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	walk = func(v any, set func(any)) {
		if m, ok := v.(map[string]any); ok {
			for _, k := range slices.Sorted(maps.Keys(m)) {
				old := m[k]
				delete(m, k)
				m[payload] = old
				emit()
				delete(m, payload)
				m[k] = old
				walk(old, func(x any) { m[k] = x })
			}
			return
		}
		if l, ok := v.([]any); ok {
			for i := range l {
				walk(l[i], func(x any) { l[i] = x })
			}
			return
		}
		set(payload)
		emit()
		set(v)
	}
	walk(doc, func(any) {})
	return out
}

type attack struct {
	*client
	admin string
	sent  int
	want  string

	backups bool // a route about backups, which an attack may have changed
	restore bool // over an app, which has to be suspended
	kaisen  bool // a route of Kaisen's
	wrote   bool // since the build was made
}

// state is what no request below may change: who exists, what they may do, and the tables themselves.
func (a *attack) state() string {
	var b strings.Builder
	rows, err := a.db.RawForTests().Query("SELECT id, role, (SELECT COUNT(*) FROM api_keys WHERE id <= 3), (SELECT COUNT(*) FROM apps WHERE id <= 67) FROM users WHERE id <= 8 ORDER BY id")
	if err != nil {
		a.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, keys, apps int
		var role string
		if err := rows.Scan(&id, &role, &keys, &apps); err != nil {
			a.t.Fatal(err)
		}
		fmt.Fprintln(&b, id, role, keys, apps)
	}
	return b.String()
}

func newAttack(t testing.TB) *attack {
	c := start(t, withBackupsOn(map[string]string{"ROOT_MANAGEMENT_KEY": strings.Repeat("root-key-for-tests-", 2), "VOLUMES_ENABLED": "1", "OWNER_RESOURCE_CHANGES_PER_HOUR": "100000",
		"DEPLOY_HOOK_TOKEN_MAX": "100000", "RUN_MAX_PER_DAY": "100000"}))
	a := &attack{client: c, admin: c.signup("admin@example.com")}
	c.signup("two@example.com")
	c.signup("three@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.oversight()
	c.deployed()
	c.flagged()
	c.backedUp()
	c.building()
	c.api.cfg.DatabaseURL = "mysql://not-used" // for the platform's own backups
	c.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (50, 1, 'owner', '2026-01-01 00:00:00')")
	c.exec("UPDATE projects SET app_limit = 90 WHERE id = 50")
	a.want = a.state()
	return a
}

// ready undoes what an earlier attack may have done legitimately, so that each one gets as far as it can.
func (a *attack) ready() {
	a.exec("UPDATE users SET status = 'active' WHERE id = 2")
	a.exec("DELETE FROM app_env_vars WHERE app_id > 67")
	a.exec("DELETE FROM apps WHERE id > 67")
	a.exec("UPDATE projects SET status = 'active' WHERE id IN (2, 50)")
	a.exec("UPDATE api_keys SET disabled_at = NULL, revoked_at = NULL WHERE id = 2")
	a.exec("UPDATE apps SET status = 'running', project_id = 50, custom_domain = 'fifty.example.net', custom_domain_token = 'fifty-token' WHERE id = 50")
	a.exec("UPDATE app_events SET dismissed_at = NULL WHERE id = 1")
	a.exec("UPDATE apps SET sleeping = FALSE, image = 'reg.example.com/app:1' WHERE id = 50")
	a.hooked()
	a.exec("DELETE FROM app_jobs WHERE id > 1")
	a.exec("DELETE FROM app_runs WHERE id > 1")
	a.exec("DELETE FROM notification_channels WHERE id > 2")
	a.exec("DELETE FROM auth_throttle")
	if a.kaisen && a.wrote {
		a.building()
		a.wrote = false
	}
	if a.backups {
		a.backedUp()
		if a.restore {
			a.exec("UPDATE apps SET status = 'suspended', suspended_via = 'admin' WHERE id = 50")
		}
	}
	a.api.links.hit = nil
	a.exec("DELETE FROM projects WHERE id > 66 AND id NOT IN (SELECT project_id FROM project_members)")
}

func (a *attack) send(name, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	a.t.Helper()
	a.sent++
	h := append([]string{"X-Forwarded-For", fmt.Sprintf("10.%d.%d.%d", a.sent>>16, a.sent>>8&255, a.sent&255)}, headers...)
	began := time.Now()
	w := a.do(method, path, body, h...)
	took := time.Since(began)
	a.wrote = a.wrote || w.Code < 400 && !safeMethod(method)
	lower := strings.ToLower(w.Body.String())
	switch {
	case w.Code >= 500:
		a.t.Errorf("%s: status %d", name, w.Code)
	case took > slept:
		a.t.Errorf("%s: took %v, so the database slept", name, took)
	case strings.Contains(lower, "sql syntax"), strings.Contains(lower, "sqlstate"), strings.Contains(lower, "sqlite"), strings.Contains(lower, "$2b$"):
		a.t.Errorf("%s: the answer shows the database: %s", name, w.Body)
	}
	return w
}

func (a *attack) unchanged(name string) {
	a.t.Helper()
	if got := a.state(); got != a.want {
		a.t.Fatalf("%s changed who can do what:\n%s\nwas\n%s", name, got, a.want)
	}
}

func escape(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

func TestInjectionThroughEveryInput(t *testing.T) {
	const shards = 6
	for i := range shards {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			var mine []route
			for n, r := range routes {
				if n%shards == i {
					mine = append(mine, r)
				}
			}
			attackRoutes(t, mine)
		})
	}
}

func attackRoutes(t *testing.T, routes []route) {
	a := newAttack(t)
	root := strings.Repeat("root-key-for-tests-", 2)
	for _, r := range routes {
		route := r.method + " " + r.path
		a.backups, a.restore = strings.Contains(r.path, "backup"), strings.HasPrefix(r.path, "/admin/backups/")
		a.kaisen = strings.Contains(r.path, "kaisen")
		as := []string{"Cookie", a.admin}
		if r.guard == rootKey {
			as = []string{"Authorization", "Bearer " + root}
		}
		if r.path == "/hooks/deploy" {
			as = []string{"Authorization", "Bearer " + hookToken}
		}
		body, ok := bodies[route]
		if r.json && !ok {
			t.Errorf("%s takes a body: add one that works to bodies", route)
			continue
		}
		for _, p := range payloads {
			name := fmt.Sprintf("%s with %q", route, p)
			for param := range ids { // every id and token in the path
				if !strings.Contains(r.path, param) {
					continue
				}
				a.ready()
				w := a.send(name+" as "+param, r.method, fillPath(strings.ReplaceAll(r.path, param, escape(p))), body, as...)
				if w.Code < 400 && !(param == "{name}" && p == "_") { // which is a fine name
					t.Errorf("%s as %s was accepted: %d %s", name, param, w.Code, w.Body)
				}
			}
			for _, q := range queries[route] {
				a.ready()
				a.send(name+" as "+q, r.method, fillPath(r.path)+"?"+needed[route]+q+"="+escape(p), body, as...)
			}
			if body != "" && !r.json { // a file
				a.ready()
				a.send(name+" as the file", r.method, fillPath(r.path)+"?"+needed[route], p, as...)
			}
			if r.json {
				for _, b := range attacked(t, body, p) {
					a.ready()
					a.send(name+" in "+b, r.method, fillPath(r.path), b, as...)
				}
			}
		}
		if route == "POST /auth/change-password" { // the payloads that made a password
			a.exec("UPDATE users SET password_hash = (SELECT password_hash FROM (SELECT password_hash FROM users WHERE id = 2) x) WHERE id = 1")
		}
		a.unchanged(route)
	}
	t.Logf("%d requests", a.sent)
}

// Headers reach the database too: the key's hash, the address for throttling and the host of a sleeping app.
func TestInjectionThroughHeaders(t *testing.T) {
	t.Parallel()
	a := newAttack(t)
	for _, p := range payloads {
		p = strings.NewReplacer("\x00", "", "\x1a", "").Replace(p) // net/http refuses these before we see them
		for _, h := range [][]string{{"Authorization", "Bearer " + p}, {"Cookie", "session=" + url.QueryEscape(p)}, {"Cookie", "session=" + p}, {"X-Forwarded-For", p}, {"X-Forwarded-For", "1.1.1.1, " + p}} {
			if w := a.send(fmt.Sprint(h), "GET", "/api/keys", "", h...); w.Code < 400 {
				t.Errorf("%q got in: %d", h, w.Code)
			}
			a.send(fmt.Sprint(h), "POST", "/auth/login", `{"email":"nobody@example.com","password":"x"}`, h...)
		}
		for _, h := range []string{"Origin", "User-Agent", "Referer", "If-None-Match", "Accept"} {
			a.send(h+": "+p, "GET", "/auth/me", "", "Cookie", a.admin, h, p)
		}
		a.send("Host: "+p, "GET", "/", "", "Host", p+".picopaas.xyz")
	}
	a.unchanged("headers")
}

// The same for a spec, whose text is YAML inside JSON.
func TestHostileSpecs(t *testing.T) {
	t.Parallel()
	a := newAttack(t)
	for _, p := range payloads {
		for _, field := range []string{"name", "image", "project", "port", "KEY", "env", "secret", "mount", "health"} {
			a.ready()
			text := func(f, normal string) string {
				if f == field {
					normal = p
				}
				b, _ := json.Marshal(normal) // JSON's strings are YAML's too
				return string(b)
			}
			doc := fmt.Sprintf("apiVersion: picopaas/v1\nname: %s\nimage: %s\nproject: %s\nport: %s\nenv: {%s: %s}\nsecrets: [%s]\nresources: {volume: {mountPath: %s}}\nhealthCheck: {path: %s}\n",
				text("name", "new"), text("image", "x"), text("project", "team-50"), strings.Trim(text("port", "8080"), `"`), text("KEY", "A"), text("env", "x"), text("secret", "TOKEN"), text("mount", "/srv"), text("health", "/"))
			body, _ := json.Marshal(map[string]any{"spec": doc, "secrets": map[string]string{strings.Trim(text("secret", "TOKEN"), `"`): p}})
			w := a.send(field+": "+p, "POST", "/apps/spec", string(body), "Cookie", a.admin)
			if fine := field == "name" || field == "env" || field == "image"; fine && !strings.ContainsAny(p, "\x00\x1a") && w.Code != 200 {
				t.Errorf("%s: %q is only text: %d %s", field, p, w.Code, w.Body)
			}
		}
	}
	a.unchanged("specs")
}

// Text that people may write is kept to the letter, and a search for it finds that and nothing else.
func TestHostileTextIsJustText(t *testing.T) {
	t.Parallel()
	a := newAttack(t)
	for _, p := range payloads {
		if strings.ContainsAny(p, "\x00\x1a") {
			continue
		}
		body, _ := json.Marshal(map[string]string{"name": p})
		w := a.want2(201, a.send(p, "POST", "/projects", string(body), "Cookie", a.admin))
		var made struct {
			ID   int
			Name string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || made.Name != strings.TrimSpace(p) {
			t.Errorf("%q was stored as %q, %v", p, made.Name, err)
		}
		var found struct{ Items []struct{ Name string } }
		w = a.want2(200, a.send(p, "GET", "/admin/projects?limit=100&q="+escape(p), "", "Cookie", a.admin))
		if err := json.Unmarshal(w.Body.Bytes(), &found); err != nil || len(found.Items) != 1 || found.Items[0].Name != made.Name {
			t.Errorf("a search for %q found %v, %v", p, found.Items, err)
		}
		a.exec("DELETE FROM project_members WHERE project_id = ?", made.ID)
		a.exec("DELETE FROM projects WHERE id = ?", made.ID)
	}
}

func (a *attack) want2(status int, w *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	a.t.Helper()
	return a.client.want(status, w)
}

// The payloads must be able to hurt: against a query with the text pasted in, each kind of damage these tests look for
// shows up on this database.
func TestPayloadsWork(t *testing.T) {
	a := newAttack(t)
	var matched, failed, sleeps bool
	for _, p := range payloads {
		if strings.Contains(p, "UPDATE") || strings.Contains(p, "DROP") {
			continue
		}
		began := time.Now()
		var n int
		err := a.db.RawForTests().QueryRow("SELECT COUNT(*) FROM users WHERE email = '" + p + "'").Scan(&n)
		failed = failed || err != nil
		matched = matched || n > 1
		sleeps = sleeps || time.Since(began) > slept
	}
	if server := os.Getenv("TEST_DATABASE_URL"); !matched || !failed || !sleeps && server != "" {
		t.Errorf("matched %v, broke the query %v, slept %v", matched, failed, sleeps)
	}
	_, _ = a.db.RawForTests().Exec("UPDATE users SET role = 'platform_admin'")
	if a.state() == a.want {
		t.Error("state doesn't notice a changed role")
	}
}

// FuzzRequest sends made-up requests as an administrator: a route, an id, a query string, a body and a header.
func FuzzRequest(f *testing.F) {
	storetest.SQLiteOnly(f)
	a := newAttack(f)
	for i, r := range routes {
		f.Add(uint8(i), "50", "limit=1&q=a", bodies[r.method+" "+r.path], "10.1.1.1")
	}
	for i, p := range payloads {
		f.Add(uint8(i), p, "q="+p, `{"name":"`+p+`"}`, p)
	}
	f.Fuzz(func(t *testing.T, route uint8, id, query, body, from string) {
		r := routes[int(route)%len(routes)]
		if r.path == "/auth/register" || r.path == "/auth/login" || r.path == "/auth/change-password" || strings.HasSuffix(r.path, "/reset-password") {
			t.Skip() // bcrypt makes these too slow; the parsers behind them have their own targets
		}
		a.t = t
		path := r.path
		for param := range ids {
			path = strings.ReplaceAll(path, param, escape(id))
		}
		req := httptest.NewRequest(r.method, "http://localhost/", strings.NewReader(body))
		req.URL.Path, req.URL.RawPath, req.URL.RawQuery = "", "", query
		if u, err := url.PathUnescape(path); err == nil {
			req.URL.Path, req.URL.RawPath = u, path
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cookie", a.admin)
		req.Header.Set("X-Forwarded-For", from)
		w := httptest.NewRecorder()
		a.api.ServeHTTP(w, req)
		if w.Code >= 500 {
			t.Fatalf("%s %s?%s %q: %d", r.method, path, query, body, w.Code)
		}
		// Real changes are allowed here (the caller is an admin); a lost table or a broken schema isn't.
		a.exec("UPDATE users SET role = 'platform_admin', status = 'active' WHERE id = 1")
		if got := a.text("SELECT COUNT(*) FROM users WHERE id <= 8"); got != "8" {
			t.Fatalf("%s %s?%s %q: %s users left", r.method, path, query, body, got)
		}
	})
}
