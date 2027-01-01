package reconciler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

const (
	deployment = "/apis/apps/v1/namespaces/app-1/deployments/app-1"
	secret     = "/api/v1/namespaces/app-1/secrets/app-1-env"
	pod        = "/api/v1/namespaces/app-1/pods/p"
)

// platform is a reconciler whose cluster, servers and registry are made up.
type platform struct {
	*Reconciler
	*services
	t     *testing.T
	cfg   *config.Config
	kube  *kubetest.Server
	plain *sql.DB
}

func setup(t *testing.T, env ...string) *platform {
	t.Helper()
	vars := map[string]string{"ENVIRONMENT": "dev", "DATABASE_URL": storetest.New(t), "VOLUMES_ENABLED": "1"}
	for i := 0; i < len(env); i += 2 {
		vars[env[i]] = env[i+1]
	}
	cfg, err := config.Load(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	box, err := fernet.New(cfg.FernetKey)
	if err != nil {
		t.Fatal(err)
	}
	p := &platform{services: &services{step: step{Sizes: map[string]int64{}}}, t: t, cfg: cfg, kube: kubetest.New(t), plain: db.RawForTests()}
	p.Reconciler = New(cfg, db, box, p.deps(p.kube))
	p.exec("INSERT INTO users (id, email, password_hash, role, app_limit, created_at) VALUES (1, 'o@example.com', 'x', 'user', 5, '2026-01-01 00:00:00')")
	p.exec("INSERT INTO db_servers (id, name, host, port, admin_user, admin_password_encrypted, max_databases, status, created_at) VALUES (1, 's', 'db.example.com', 3306, 'root', '" +
		p.token("admin") + "', 5, 'active', '2026-01-01 00:00:00')")
	return p
}

func (p *platform) exec(q string) {
	p.t.Helper()
	if _, err := p.plain.Exec(q); err != nil {
		p.t.Fatalf("%v in %s", err, q)
	}
}

func (p *platform) token(plain string) string {
	s, err := p.box.Encrypt(plain)
	if err != nil {
		p.t.Fatal(err)
	}
	return s
}

// app adds app number id. more are further columns as SQL literals.
func (p *platform) app(id int, status string, more map[string]string) {
	p.t.Helper()
	c := map[string]string{"id": fmt.Sprint(id), "owner_id": "1", "name": "'a'", "hostname": fmt.Sprintf("'h%d'", id), "image": "'example/app:v1'", "image_digest": "'sha256:one'", "port": "8080",
		"want_db": "FALSE", "want_storage": "FALSE", "status": "'" + status + "'", "created_at": "'2026-01-01 00:00:00'"}
	maps.Copy(c, more)
	keys := slices.Sorted(maps.Keys(c))
	values := make([]string, len(keys))
	for i, k := range keys {
		values[i] = c[k]
	}
	p.exec("INSERT INTO apps (" + strings.Join(keys, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")")
}

func (p *platform) database(app int, over string) {
	p.exec(fmt.Sprintf("INSERT INTO app_databases (app_id, db_server_id, db_name, db_user, password_encrypted, size_bytes, over_quota, created_at) VALUES (%d, 1, 'app_%d', 'app_%d', '%s', 0, %s, '2026-01-01 00:00:00')",
		app, app, app, p.token("not-the-password"), over))
}

func (p *platform) bucket(app int, over string) {
	p.exec(fmt.Sprintf("INSERT INTO app_storage (app_id, bucket, endpoint, region, access_key, secret_key_encrypted, size_bytes, over_quota, created_at) VALUES (%d, 'pp-%d', 'https://s.example.com', 'r', 'old', '%s', 0, %s, '2026-01-01 00:00:00')",
		app, app, p.token("not-the-password"), over))
}

func (p *platform) version(app int, digest string) {
	p.exec(fmt.Sprintf("INSERT INTO app_image_history (app_id, digest, image_ref, created_at) VALUES (%d, '%s', 'example/app:old', '2026-01-01 00:00:00')", app, digest))
}

// is compares one value.
func (p *platform) is(q, want string) {
	p.t.Helper()
	var got sql.NullString
	if err := p.plain.QueryRow(q).Scan(&got); err != nil {
		p.t.Fatalf("%v in %s", err, q)
	}
	if got.String != want {
		p.t.Errorf("%s is %q, want %q", q, got.String, want)
	}
}

func (p *platform) status(want string) {
	p.t.Helper()
	p.is("SELECT status FROM apps WHERE id = 1", want)
}

func (p *platform) pass() {
	p.t.Helper()
	if err := p.Pass(p.t.Context()); err != nil {
		p.t.Fatal(err)
	}
}

func (p *platform) called(want ...string) {
	p.t.Helper()
	got := make([]string, len(p.calls))
	for i, c := range p.calls {
		got[i] = fmt.Sprint(c[0])
	}
	p.calls = nil
	if !slices.Equal(got, want) {
		p.t.Errorf("called %q, want %q", got, want)
	}
}

// ready says that the pods of app 1 do well.
func (p *platform) ready() {
	d := p.kube.Get(deployment)
	if d == nil {
		p.t.Fatal("nothing was deployed")
	}
	d["status"] = map[string]any{"observedGeneration": 9, "replicas": 1, "updatedReplicas": 1, "readyReplicas": 1, "availableReplicas": 1}
	p.kube.Put(deployment, d)
}

// broken says that they start and end again.
func (p *platform) broken() {
	p.kube.Put(pod, kubetest.Object{"metadata": map[string]any{"name": "p", "namespace": "app-1", "creationTimestamp": "2026-01-01T00:00:00Z"}, "status": map[string]any{"phase": "Running",
		"containerStatuses": []any{map[string]any{"name": "app", "restartCount": 5, "state": map[string]any{"waiting": map[string]any{"reason": "CrashLoopBackOff"}}}}}})
}

func TestDeploy(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "pending", map[string]string{"want_db": "TRUE", "want_storage": "TRUE"})
	key := "`key`"
	if p.db.Dialect == store.Postgres {
		key = `"key"`
	}
	for k, v := range map[string]string{"URL": "${{ db.url }}", "BOTH": "${{ app.host }} ${{ storage.secret_key }}"} {
		p.exec("INSERT INTO app_env_vars (app_id, " + key + ", value_encrypted, is_secret) VALUES (1, '" + k + "', '" + p.token(v) + "', FALSE)")
	}
	p.pass()
	p.called("create", "bucket")
	p.status("deploying")
	env := p.kube.Get(secret)
	if env == nil {
		t.Fatal("no Secret among", slices.Sorted(maps.Keys(p.kube.All())))
	}
	got := fmt.Sprint(env["stringData"], env["data"])
	for _, want := range []string{"URL:mysql://app_1:password1@db.example.com:3306/app_1", "BOTH:h1." + p.cfg.AppDomain + " not-the-password1-01"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
	p.ready()
	p.pass()
	p.status("running")
	p.is("SELECT digest FROM app_image_history WHERE app_id = 1", "sha256:one")
	p.calls = nil
	p.pass() // the connection limit is set once
	p.kube.Calls()
	p.calls = nil
	p.pass()
	p.called()
	if c := p.kube.Calls(); len(c) > 0 {
		t.Error("nothing had changed, but the cluster was asked to", c)
	}
	p.kube.Remove("/api/v1/namespaces/app-1") // another cluster
	p.pass()
	if p.kube.Get(deployment) == nil {
		t.Error("an app without its namespace wasn't deployed again")
	}
}

// What happens to an app while the reconciler works on it wins, whatever the result of that work.
func TestLaterChangesWin(t *testing.T) {
	t.Parallel()
	changes := map[string]string{"edit": "status = 'pending', image = 'example/app:v2'", "suspension": "status = 'suspended', status_detail = NULL", "deletion": "deleted_at = '2026-01-02 00:00:00'"}
	for name, set := range changes {
		for _, from := range []string{"pending", "deploying", "running", "error"} {
			for _, result := range []string{"ready", "broken", "refused", "rollback"} {
				t.Run(name+"/"+from+"/"+result, func(t *testing.T) {
					t.Parallel()
					p := setup(t)
					p.app(1, from, map[string]string{"error_count": "1"})
					if result == "rollback" {
						p.version(1, "sha256:old")
					}
					if result == "ready" {
						p.kube.Put(deployment, kubetest.Object{"metadata": map[string]any{"name": "app-1"}})
						p.ready()
					} else {
						p.broken()
					}
					done := false
					p.kube.Fail(func(method, path string) int {
						if method == "PATCH" && path == deployment && !done {
							done = true
							p.exec("UPDATE apps SET " + set + " WHERE id = 1")
							if result == "refused" {
								return 500
							}
						}
						return 0
					})
					d, err := p.load(t.Context(), 1)
					if err != nil {
						t.Fatal(err)
					}
					if from == "running" {
						err = p.look(t.Context(), d, false, false)
					} else {
						err = p.deploy(t.Context(), 1, false)
					}
					if err != nil || !done {
						t.Fatal(err, done)
					}
					switch name {
					case "edit":
						p.status("pending")
						p.is("SELECT image FROM apps WHERE id = 1", "example/app:v2")
					case "suspension":
						p.status("suspended")
						p.is("SELECT status_detail FROM apps WHERE id = 1", "")
					default:
						p.is("SELECT CASE WHEN status IN ('deploying', '"+from+"') THEN 'as it was' ELSE status END FROM apps WHERE id = 1", "as it was")
					}
					p.is("SELECT COUNT(*) FROM app_events", "0")
				})
			}
		}
	}
}

func TestSuspend(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "suspended", nil)
	p.kube.Put("/apis/networking.k8s.io/v1/namespaces/app-1/ingresses/app-1", kubetest.Object{"metadata": map[string]any{"name": "app-1"}})
	p.kube.Fail(func(method, _ string) int { return map[string]int{"PATCH": 500}[method] })
	p.pass()
	p.is("SELECT status_detail FROM apps WHERE id = 1", "") // so it's tried again
	p.status("suspended")
	p.kube.Fail(nil)
	p.pass()
	p.status("suspended")
	p.is("SELECT status_detail FROM apps WHERE id = 1", suspended)
	if p.kube.Get("/apis/networking.k8s.io/v1/namespaces/app-1/ingresses/app-1") != nil {
		t.Error("a suspended app can still be reached")
	}
	if n := p.kube.Get(deployment)["spec"].(map[string]any)["replicas"]; fmt.Sprint(n) != "0" {
		t.Error("a suspended app has replicas:", n)
	}
	p.kube.Calls()
	p.pass()
	if c := p.kube.Calls(); len(c) > 0 {
		t.Error("done, and still", c)
	}
}

func TestSleep(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "pending", map[string]string{"sleeping": "TRUE", "error_count": "3"})
	p.pass()
	p.status("sleeping")
	p.is("SELECT error_count FROM apps WHERE id = 1", "0")
	if p.kube.Get("/apis/networking.k8s.io/v1/namespaces/app-1/ingresses/app-1") == nil {
		t.Error("a sleeping app keeps its address")
	}
}

func TestFailures(t *testing.T) {
	t.Parallel()
	longAgo := "'2026-01-01 00:00:00'"
	for _, x := range []struct {
		name, reason, words string
		app                 map[string]string
		before              func(*platform)
	}{
		{"no room", "db_capacity", "No database space", map[string]string{"want_db": "TRUE"}, func(p *platform) { p.exec("UPDATE db_servers SET max_databases = 0") }},
		{"draining", "db_capacity", "No database space", map[string]string{"want_db": "TRUE"}, func(p *platform) { p.exec("UPDATE db_servers SET status = 'draining'") }},
		{"database", "db_failed", "create your database", map[string]string{"want_db": "TRUE"}, func(p *platform) { p.Broken = [][2]any{{"create", 1}} }},
		{"unreadable server", "db_failed", "create your database", map[string]string{"want_db": "TRUE"}, func(p *platform) { p.exec("UPDATE db_servers SET admin_password_encrypted = 'x'") }},
		{"bucket", "storage_failed", "storage bucket", map[string]string{"want_storage": "TRUE"}, func(p *platform) { p.Broken = [][2]any{{"bucket", 1}} }},
		{"no object store", "storage_failed", "storage bucket", map[string]string{"want_storage": "TRUE"}, func(p *platform) { p.Reconciler.Objects = nil }},
		{"unreadable password", "unreadable_secrets", "can't be read", map[string]string{"want_db": "TRUE"}, func(p *platform) {
			p.database(1, "FALSE")
			p.exec("UPDATE app_databases SET password_encrypted = 'x'")
		}},
		{"unreadable key", "unreadable_secrets", "can't be read", map[string]string{"want_storage": "TRUE"}, func(p *platform) {
			p.bucket(1, "FALSE")
			p.exec("UPDATE app_storage SET secret_key_encrypted = 'x'")
		}},
		{"refused", "unknown", "Couldn't deploy", nil, func(p *platform) {
			p.kube.Fail(func(m, path string) int { return map[bool]int{true: 403}[m == "PATCH" && path == deployment] })
		}},
		{"crash", "crash_loop", "listens on port 8080", nil, (*platform).broken},
		{"late", "timeout", "no pod was started", map[string]string{"status": "'deploying'", "deploying_since": longAgo}, func(*platform) {}},
		{"late and unwell", "timeout", "health check on /up", map[string]string{"status": "'deploying'", "deploying_since": longAgo, "health_check_enabled": "TRUE", "health_check_path": "'/up'"}, func(p *platform) {
			p.kube.Put(pod, kubetest.Object{"metadata": map[string]any{"name": "p", "namespace": "app-1", "creationTimestamp": "2026-01-01T00:00:00Z"}, "status": map[string]any{"phase": "Running",
				"containerStatuses": []any{map[string]any{"name": "app", "ready": false, "restartCount": 0, "state": map[string]any{"running": map[string]any{}}}}}})
		}},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			p := setup(t)
			p.app(1, "pending", x.app)
			x.before(p)
			p.pass()
			p.status("error")
			p.is("SELECT status_reason FROM apps WHERE id = 1", x.reason)
			p.is("SELECT error_count FROM apps WHERE id = 1", "1")
			p.is("SELECT CASE WHEN status_detail LIKE '%"+strings.ReplaceAll(x.words, "'", "''")+"%' THEN 'said' ELSE status_detail END FROM apps WHERE id = 1", "said")
			p.kube.Calls()
			p.pass() // too early to try again
			if c := p.kube.Calls(); len(c) > 0 {
				t.Error("tried again at once:", c)
			}
		})
	}
}

func TestRollBack(t *testing.T) {
	t.Parallel()
	for _, from := range []string{"pending", "running"} {
		p := setup(t)
		p.app(1, from, nil)
		p.version(1, "sha256:old")
		p.broken()
		p.pass()
		p.status("pending")
		p.is("SELECT image_digest FROM apps WHERE id = 1", "sha256:old")
		p.is("SELECT rejected_digest FROM apps WHERE id = 1", "sha256:one")
		p.is("SELECT COUNT(*) FROM app_image_history", "1") // the bad one isn't a version that ran
		p.is("SELECT kind FROM app_events", "rollback")
		p.is("SELECT action FROM audit_log", "app.auto_rollback")
		p.pass()
		p.status("error") // the old one fails as well, and there is nothing else
	}
}

func TestRecovery(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]string{"crash_loop": "running", "unknown": "error"} {
		p := setup(t)
		p.app(1, "error", map[string]string{"status_reason": "'" + reason + "'", "rendered_hash": "'x'", "error_count": "9", "last_attempt_at": "'" + time.Now().UTC().Format(time.DateTime) + "'"})
		p.kube.Put(deployment, kubetest.Object{"metadata": map[string]any{"name": "app-1"}, "spec": map[string]any{"replicas": 1}})
		p.ready()
		p.kube.Fail(func(string, string) int { return 500 })
		p.pass()
		p.status("error")
		p.kube.Fail(nil)
		p.pass()
		p.status(want)
	}
}

func TestDelete(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "running", map[string]string{"deleted_at": "'2026-01-02 00:00:00'", "custom_domain": "'www.example.com'"})
	p.database(1, "FALSE")
	p.bucket(1, "FALSE")
	p.exec("INSERT INTO projects (id, name, slug, is_personal, created_by, created_at) VALUES (1, 'p', 'p', FALSE, 1, '2026-01-01 00:00:00')")
	for id, deleted := range []string{1: "'2026-01-01 00:00:00'", 2: "NULL"} { // Kaisen builds: only what nobody else needs goes
		if deleted != "" {
			p.exec(fmt.Sprintf("INSERT INTO kaisen_builds (id, project_id, created_by, name, slug, brief, status, created_at, app_id, deleted_at) VALUES (%[1]d, 1, 1, 'b', 'b%[1]d', 'b', 'done', '2026-01-01 00:00:00', 1, %[2]s)", id, deleted))
			p.exec(fmt.Sprintf("INSERT INTO kaisen_assets (build_id, kind, path, name_orig, mime, ext, size, sha256, orig_sha256, description, version, data, created_at, updated_at) VALUES (%[1]d, 'asset', 'a', 'a', 'm', 'png', 1, 's', 's', '', 1, 'x', '2026-01-01 00:00:00', '2026-01-01 00:00:00')", id))
			p.exec(fmt.Sprintf("INSERT INTO kaisen_bundles (build_id, token_hash, sha256, data, created_at) VALUES (%[1]d, 't%[1]d', 's', 'x', '2026-01-01 00:00:00')", id))
		}
	}
	p.kube.Put("/api/v1/namespaces/app-1", kubetest.Object{"metadata": map[string]any{"name": "app-1"}})
	done, failure := false, error(nil)
	p.LastBackup = func(context.Context, *store.Deploy) (bool, error) { return done, failure }
	p.pass()
	p.called()
	if p.kube.Get("/api/v1/namespaces/app-1") == nil {
		t.Fatal("deleted before the last backup was done")
	}
	failure = errors.New("no backup") // must not keep the app forever
	p.Broken = [][2]any{{"drop", 1}, {"delete bucket", 1}}
	p.pass()
	p.called("drop", "delete bucket")
	p.status("running")
	p.is("SELECT custom_domain FROM apps", "www.example.com") // nobody else gets it while anything is left
	p.is("SELECT COUNT(*) FROM app_databases", "1")
	p.Broken, done, failure = [][2]any{{"delete bucket", 1}}, true, nil
	p.pass()
	p.is("SELECT COUNT(*) FROM app_databases", "0")
	p.status("running")
	p.is("SELECT COUNT(*) FROM kaisen_bundles", "2")
	p.calls, p.Broken = nil, nil
	p.pass()
	p.called("delete bucket")
	p.status("deleted")
	p.is("SELECT MAX(build_id) + COUNT(*) FROM kaisen_bundles", "3")
	p.is("SELECT MAX(build_id) + COUNT(*) FROM kaisen_assets", "3")
	p.is("SELECT custom_domain FROM apps", "")
	p.pass()
	p.called()

	p.app(2, "error", map[string]string{"deleted_at": "'2026-01-02 00:00:00'"})
	p.bucket(2, "FALSE")
	p.Reconciler.Objects = nil // switched off since: the bucket still exists, so its app can't be done
	p.pass()
	p.is("SELECT status FROM apps WHERE id = 2", "error")
}

// A server that is told to stop must not lose what it just made.
func TestStoppedWhileCreating(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "pending", map[string]string{"want_storage": "TRUE", "want_db": "TRUE"})
	ctx, stop := context.WithCancel(t.Context())
	p.hook = func(string, int64) { stop() }
	if err := p.Pass(ctx); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	p.is("SELECT COUNT(*) FROM app_databases", "1")
	p.is("SELECT COUNT(*) FROM app_storage", "1")
	for _, f := range []func(context.Context) error{p.CheckDatabases, p.CheckBuckets, p.WatchImages} {
		if err := f(ctx); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}
}

func TestDatabaseLimit(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "running", nil)
	p.app(2, "suspended", nil)
	p.app(3, "deleted", nil)
	for id := range 3 {
		p.database(id+1, "FALSE")
		p.Sizes[fmt.Sprint(id+1)] = 1 << 40
	}
	p.Ended = map[string]struct {
		Listed, Killed, Failed int64
		ListFailed             bool `json:"list_failed"`
		Path                   string
	}{"1": {Path: "admin", ListFailed: true}, "2": {Path: "admin", ListFailed: true}}
	if err := p.CheckDatabases(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.called("size", "freeze", "size", "freeze")
	p.status("pending") // restarted: a session may still be open
	p.is("SELECT status FROM apps WHERE id = 2", "suspended")
	p.is("SELECT COUNT(*) FROM app_databases WHERE over_quota = TRUE", "2")
	p.exec("UPDATE apps SET status = 'running' WHERE id = 1")
	if err := p.CheckApp(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	p.called("size", "freeze") // each time, but without another restart
	p.status("running")
	p.Sizes["1"] = 5
	p.Broken = [][2]any{{"unfreeze", 1}}
	if err := p.CheckApp(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	p.is("SELECT over_quota FROM app_databases WHERE app_id = 1", p.yes())
	p.Broken = nil
	if err := p.CheckApp(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	p.is("SELECT size_bytes FROM app_databases WHERE app_id = 1", "5")
	p.is("SELECT COUNT(*) FROM app_databases WHERE app_id = 1 AND over_quota = FALSE", "1")
}

func (p *platform) yes() string {
	return map[bool]string{true: "true", false: "1"}[p.db.Dialect == store.Postgres]
}

func TestBucketLimit(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "running", nil)
	p.bucket(1, "FALSE")
	p.Sizes["1"], p.NewKeys = 1<<40, true
	check := func(want ...string) {
		t.Helper()
		if err := p.CheckBuckets(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.called(want...)
	}
	check("bucket size", "read-only")
	p.status("pending")
	p.is("SELECT access_key FROM app_storage", "key1-01")
	// The pods may still have the old key. It lives until the check that comes ten minutes after the new one was made.
	for _, x := range []struct {
		status string
		wait   int64
	}{{"pending", 330}, {"deploying", 330}, {"error", 330}, {"running", 0}, {"sleeping", 0}, {"suspended", 0}} {
		p.exec("UPDATE apps SET status = '" + x.status + "'")
		p.calls = nil
		if err := p.CheckBuckets(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(p.calls[len(p.calls)-1]); got != fmt.Sprintf("[revoke 1 key1-01 %d]", x.wait) {
			t.Errorf("%s: %s", x.status, got)
		}
	}
	p.calls = nil
	p.Sizes["1"] = 5
	check("bucket size", "read-only")
	p.status("suspended") // a new key doesn't wake it
	p.Reconciler.Objects = nil
	check()
	if err := p.RotateBucket(t.Context(), &store.Bucket{AppID: 1, KeyID: p.key()}); !errors.Is(err, errNoStore) {
		t.Error(err)
	}
}

// key is the stored key of the only bucket.
func (p *platform) key() (k string) {
	_ = p.plain.QueryRow("SELECT access_key FROM app_storage").Scan(&k)
	return k
}

// A check and a rotation at the same time: the later one gives up and deletes its key. Else an app over its limit could get
// back the right to write, or keep a key that is revoked.
func TestKeyChangedMeanwhile(t *testing.T) {
	t.Parallel()
	for _, call := range []string{"rotate", "read-only"} {
		p := setup(t)
		p.app(1, "running", nil)
		p.bucket(1, "FALSE")
		p.Sizes["1"], p.NewKeys = 1<<40, true
		p.hook = func(c string, _ int64) {
			if c == call {
				p.exec("UPDATE app_storage SET access_key = 'other'")
			}
		}
		if call == "rotate" {
			if err := p.RotateBucket(t.Context(), &store.Bucket{AppID: 1, KeyID: "old"}); err == nil {
				t.Error("the rotation didn't notice")
			}
		} else if err := p.CheckBuckets(t.Context()); err != nil { // it logs what goes wrong with one app
			t.Fatal(err)
		}
		if got := p.key(); got != "other" || p.calls[len(p.calls)-1][0] != "delete key" {
			t.Errorf("%s: key %s, calls %v", call, got, p.calls)
		}
		p.is("SELECT COUNT(*) FROM app_storage WHERE over_quota = FALSE", "1")
		p.status("running")
	}
}

func TestRotate(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "running", nil)
	p.database(1, "FALSE")
	p.bucket(1, "FALSE")
	stored := func() (password, key string) {
		var a, b string
		if err := p.plain.QueryRow("SELECT password_encrypted, access_key FROM app_databases JOIN app_storage ON app_storage.app_id = app_databases.app_id").Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		password, err := p.box.Decrypt(a)
		if err != nil {
			t.Fatal(err)
		}
		return password, b
	}
	rotate := func() error {
		t.Helper()
		all, err := store.Databases(t.Context(), p.db, "d.app_id = ?", 1)
		if err != nil || len(all) != 1 {
			t.Fatal(err, len(all))
		}
		return p.RotateDatabase(t.Context(), all[0])
	}

	p.Broken = [][2]any{{"password", 1}, {"rotate", 1}}
	if rotate() == nil || p.RotateBucket(t.Context(), &store.Bucket{AppID: 1, KeyID: p.key()}) == nil {
		t.Error("a refused change went unnoticed")
	}
	if password, key := stored(); password != "not-the-password" || key != "old" {
		t.Error("the old credentials are gone:", password, key)
	}
	p.status("running")

	p.Broken, p.calls = nil, nil
	if err := rotate(); err != nil {
		t.Fatal(err)
	}
	if password, _ := stored(); password != p.calls[0][4] {
		t.Error("the server and the platform have different passwords")
	}
	p.status("pending")
	p.exec("UPDATE apps SET status = 'running'")

	p.calls, p.Broken = nil, [][2]any{{"revoke", 1}} // the next check revokes it
	if err := p.RotateBucket(t.Context(), &store.Bucket{AppID: 1, KeyID: p.key()}); err != nil {
		t.Fatal(err)
	}
	p.called("rotate", "revoke")
	p.status("pending")

	p.hook = func(call string, _ int64) {
		if call == "rotate" {
			p.exec("ALTER TABLE app_storage RENAME TO gone")
		}
	}
	p.Broken = [][2]any{{"delete key", 0}}
	if p.RotateBucket(t.Context(), &store.Bucket{AppID: 1, KeyID: p.key()}) == nil {
		t.Error("a key that couldn't be stored went unnoticed")
	}
	p.called("rotate", "delete key") // and never the one that the app uses

	p.hook = nil
	all, err := store.Databases(t.Context(), p.db, "TRUE")
	if err != nil {
		t.Fatal(err)
	}
	p.exec("UPDATE app_databases SET password_encrypted = '" + p.token("someone else's") + "'")
	if p.RotateDatabase(t.Context(), all[0]) == nil {
		t.Error("two rotations at once both succeeded")
	}
	p.called()
	p.exec("UPDATE db_servers SET admin_password_encrypted = 'x'")
	if rotate() == nil {
		t.Error("rotated on a server whose password can't be read")
	}
}

func TestImages(t *testing.T) {
	t.Parallel()
	image := func(digest, user string, mb int64) (out struct {
		Digest, User string
		Size         int64
	}) {
		out.Digest, out.User, out.Size = digest, user, mb*mib
		return out
	}
	for _, x := range []struct {
		name string
		app  map[string]string
		new  any
		want Outcome
		says string
	}{
		{"pinned", map[string]string{"image": "'example/app@sha256:one'"}, nil, Pinned, ""},
		{"unknown", nil, nil, Unknown, ""},
		{"same", map[string]string{"image_update_error": "'old'"}, image("sha256:one", "10001", 1), Unchanged, ""},
		{"rejected before", map[string]string{"rejected_digest": "'sha256:two'", "image_update_error": "'old'"}, image("sha256:two", "10001", 1), Unchanged, "old"},
		{"first", map[string]string{"image_digest": "NULL"}, image("sha256:two", "10001", 1), Filled, ""},
		{"new", nil, image("sha256:two", "10001", 1), Updated, ""},
		{"big", nil, image("sha256:two", "10001", 9999), Rejected, "New image for :v1 is 9999 MB, over the 512 MB limit; still running the previous version."},
		{"root", nil, image("sha256:two", "root", 1), Rejected, "New image for :v1 runs as root, which isn't allowed; still running the previous version."},
	} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			p := setup(t)
			p.app(1, "running", x.app)
			if x.new != nil {
				p.step.Images = map[string]struct {
					Digest, User string
					Size         int64
				}{"example/app:v1": x.new.(struct {
					Digest, User string
					Size         int64
				})}
			}
			p.Reconciler.Images = images{p.services}
			a, err := store.FindApp(t.Context(), p.db, "id = 1")
			if err != nil {
				t.Fatal(err)
			}
			got, err := p.Refresh(t.Context(), a, nil)
			if err != nil || got != x.want {
				t.Errorf("%s %v, want %s", got, err, x.want)
			}
			p.is("SELECT image_update_error FROM apps", x.says)
			p.status(map[bool]string{true: "pending", false: "running"}[x.want == Updated])
			p.is("SELECT COUNT(*) FROM audit_log", map[bool]string{true: "1", false: "0"}[x.want == Updated])
		})
	}
}

// An image that its owner chose while the registry was asked isn't replaced by the answer for the old one.
func TestImageChangedMeanwhile(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "running", nil)
	p.step.Images = map[string]struct {
		Digest, User string
		Size         int64
	}{"example/app:v1": {"sha256:two", "10001", 1}}
	p.hook = func(call string, _ int64) {
		if call == "image" {
			p.exec("UPDATE apps SET image = 'example/other:v9', image_digest = 'sha256:nine'")
		}
	}
	if err := p.WatchImages(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.is("SELECT image_digest FROM apps", "sha256:nine")
	p.status("running")
}

// An app that brings a bug to light doesn't keep the others from being deployed.
func TestOneBadApp(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "pending", map[string]string{"want_db": "TRUE"})
	p.app(2, "pending", nil)
	p.hook = func(string, int64) { panic("a bug") }
	p.pass()
	if p.kube.Get(strings.ReplaceAll(deployment, "app-1", "app-2")) == nil {
		t.Error("the second app isn't deployed")
	}
	p.status("pending")
}

func TestEvents(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "pending", nil)
	p.pass()
	p.ready()
	p.pass()
	ended := func(reason string, code int) kubetest.Object {
		return kubetest.Object{"metadata": map[string]any{"name": "p", "namespace": "app-1", "uid": "u", "creationTimestamp": "2026-01-01T00:00:00Z"}, "status": map[string]any{"phase": "Running",
			"containerStatuses": []any{map[string]any{"name": "app", "ready": true, "restartCount": 1, "state": map[string]any{"running": map[string]any{}},
				"lastState": map[string]any{"terminated": map[string]any{"reason": reason, "exitCode": code, "finishedAt": "2026-01-01T00:00:0" + fmt.Sprint(code%10) + "Z"}}}}}}
	}
	p.kube.Put(pod, ended("OOMKilled", 137))
	p.pass()
	p.pass()
	p.is("SELECT COUNT(*) FROM app_events", "1") // noted once
	p.kube.Put(pod, ended("Error", 3))
	p.pass()
	p.is("SELECT message FROM app_events WHERE kind = 'crashed'", "Restarted: your app exited with code 3. Check the logs.")
}

func TestInside(t *testing.T) {
	t.Parallel()
	asked, fail := 0, false
	i := inside{private: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, known: map[string]answer{}, resolve: func(context.Context, string) ([]netip.Addr, error) {
		asked++
		if fail {
			return nil, errors.New("no such name")
		}
		return []netip.Addr{netip.MustParseAddr("::ffff:10.0.0.2"), netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.1")}, nil
	}}
	want := []string{"10.0.0.1", "10.0.0.2"}
	for range 2 {
		if got := i.lookup(t.Context(), "h"); !slices.Equal(got, want) {
			t.Error(got)
		}
	}
	old := i.known["h"]
	old.at = old.at.Add(-time.Hour)
	i.known["h"], fail = old, true
	if got := i.lookup(t.Context(), "h"); !slices.Equal(got, want) || asked != 2 {
		t.Error("a failing lookup took the rule away:", got, asked)
	}
	if i.lookup(t.Context(), "") != nil {
		t.Error("no host has no address")
	}
}

func TestAddresses(t *testing.T) {
	t.Parallel()
	c := &config.Config{AppDomain: "example.com"}
	a := &store.App{Hostname: "h", Label: text("nice"), Domain: text("www.example.org"), DomainStatus: text("active")}
	for _, want := range []string{"https://www.example.org", "https://nice.example.com", "https://h.example.com"} {
		if got := URL(c, a); got != want {
			t.Errorf("%s, want %s", got, want)
		}
		if a.DomainStatus.String == "pending" {
			a.Label = text("")
		}
		a.DomainStatus = text("pending")
	}
	d := &store.Database{Name: "n", User: "u", Server: store.DBServer{Engine: "pg", Host: "h", Port: 1, CA: text("x")}}
	if got := databaseURL(d, "a b/@"); got != "postgres://u:a%20b%2F%40@h:1/n?sslmode=require" {
		t.Error(got)
	}
	if certificateBody("not a certificate") != "" {
		t.Error("made a certificate out of nothing")
	}
}

func TestOneLeader(t *testing.T) {
	p := setup(t)
	other, err := store.Dial(p.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var ran [2]atomic.Int64
	count := func(i int) []job {
		return []job{{name: "panics", every: time.Millisecond, run: func(context.Context) error { panic("a bug") }},
			{name: "fails", every: time.Millisecond, run: func(context.Context) error { ran[i].Add(1); return errors.New("no") }}}
	}
	ctx, stop := context.WithCancel(t.Context())
	wait := start(ctx, &leader{db: p.db}, count(0))
	until(t, func() bool { return ran[0].Load() > 2 })
	ctx2, stop2 := context.WithCancel(t.Context())
	wait2 := start(ctx2, &leader{db: other}, count(1))
	seen := ran[0].Load()
	until(t, func() bool { return ran[0].Load() > seen+5 })
	if p.db.Dialect != store.SQLite && ran[1].Load() > 0 { // SQLite is for one process
		t.Error("two processes did the work at once")
	}
	stop()
	wait()
	until(t, func() bool { return ran[1].Load() > 2 }) // the other one takes over
	stop2()
	wait2()
}

func until(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it never happened")
		}
	}
}

func TestStart(t *testing.T) {
	t.Parallel()
	p := setup(t, "BACKUPS_ENABLED", "1", "BACKUP_BUCKET", "b", "BACKUP_REGION", "r", "BACKUP_ACCESS_KEY_ID", "k", "BACKUP_SECRET_ACCESS_KEY", "not-the-password")
	p.app(1, "running", nil)
	p.database(1, "FALSE")
	p.Sizes["1"] = 7
	ctx, stop := context.WithCancel(t.Context())
	wait := p.Start(ctx)
	until(t, func() bool {
		var n int
		return p.plain.QueryRow("SELECT size_bytes FROM app_databases").Scan(&n) == nil && n == 7
	})
	stop()
	wait()
}

func TestPrepare(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.exec("DELETE FROM db_servers")
	ca := filepath.Join(t.TempDir(), "ca")
	if err := os.WriteFile(ca, []byte("\n-----BEGIN CERTIFICATE-----\n "), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"BOOTSTRAP_DB_HOST": "one", "BOOTSTRAP_DB_USER": "root", "BOOTSTRAP_DB_PASSWORD": "not-the-password",
		"BOOTSTRAP_PG_HOST": "two", "BOOTSTRAP_PG_USER": "admin", "BOOTSTRAP_PG_PASSWORD": "not-the-password", "BOOTSTRAP_PG_PORT": "5432", "BOOTSTRAP_PG_FLAVOR": "rds", "BOOTSTRAP_PG_CA": ca}
	prepare := func() error { return p.Prepare(t.Context(), func(k string) string { return env[k] }) }
	token := func() (out string) {
		if err := p.plain.QueryRow("SELECT admin_password_encrypted FROM db_servers WHERE name = 'primary'").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	first := token()
	if err := prepare(); err != nil || token() != first {
		t.Error("the same start changed the server", err)
	}
	p.is("SELECT port FROM db_servers WHERE name = 'primary'", "3306")
	p.is("SELECT CONCAT(host, engine, port, flavor, ca_cert) FROM db_servers WHERE name = 'primary-pg'", "twopg5432rds-----BEGIN CERTIFICATE-----\n")
	env["BOOTSTRAP_DB_HOST"], env["BOOTSTRAP_DB_PASSWORD"], env["MYSQL_SSL_CA"] = "three", "another", ca+"missing"
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	p.is("SELECT host FROM db_servers WHERE name = 'primary'", "three")
	if got, err := p.box.Decrypt(token()); got != "another" {
		t.Error("the new password wasn't stored", err)
	}

	next := strings.Repeat("A", 43) + "=" // the platform gets another key
	box, err := fernet.New(next, p.cfg.FernetKey)
	if err != nil {
		t.Fatal(err)
	}
	p.exec("UPDATE db_servers SET admin_password_encrypted = 'x' WHERE name = 'primary-pg'")
	env["BOOTSTRAP_PG_HOST"] = ""
	p.box = box
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	alone, err := fernet.New(next)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := alone.Decrypt(token()); got != "another" {
		t.Error("the old key is still needed:", err)
	}

	for k, v := range map[string]string{"BOOTSTRAP_DB_PORT": "x", "BOOTSTRAP_DB_FLAVOR": "nonsense"} {
		env[k] = v
		if err := prepare(); err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("%s=%s: %v", k, v, err)
		}
		delete(env, k)
	}
}

func TestServices(t *testing.T) {
	t.Parallel()
	load := func(env ...string) *config.Config {
		vars := map[string]string{"ENVIRONMENT": "dev"}
		for i := 0; i < len(env); i += 2 {
			vars[env[i]] = env[i+1]
		}
		c, err := config.Load(func(k string) string { return vars[k] })
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	none := func(string) string { return "" }
	if _, err := Services(load("RECONCILER_ENABLED", "1"), none); err == nil {
		t.Error("found a cluster to run in")
	}
	if d, err := Services(load(), none); err != nil { // enough for work on the pages
		t.Error(err)
	} else if _, err := d.Kube.PodInfos(context.Background(), "app-1"); err == nil {
		t.Error("asked a cluster that isn't there")
	}
	d, err := Services(load("KUBE_API_URL", "http://127.0.0.1:8001/"), none)
	if err != nil || d.Objects != nil {
		t.Error(err, d.Objects)
	}
	if a := d.Databases(dbadmin.Server{Engine: "pg"}); a == nil {
		t.Error("no administrator")
	}
	key := []string{"KUBE_API_URL", "http://127.0.0.1:8001", "OBJECT_STORE_ACCESS_KEY_ID", "k", "OBJECT_STORE_SECRET_ACCESS_KEY", "not-the-password"}
	for name, more := range map[string][]string{"spaces": {"DIGITALOCEAN_TOKEN", "t"},
		"garage": {"CLOUD_PROVIDER", "generic", "GARAGE_ADMIN_URL", "http://g", "GARAGE_ADMIN_TOKEN", "t", "OBJECT_STORE_ENDPOINT", "http://g:3900"}} {
		if d, err := Services(load(slices.Concat(key, more)...), none); err != nil || d.Objects == nil {
			t.Error(name, err)
		}
	}
}

const certificate = "-----BEGIN CERTIFICATE-----\nbm90IGEg\ncmVhbCBvbmU=\n-----END CERTIFICATE-----\n"

// An app that uses everything: a volume with backups, a PostgreSQL server with a CA, a bucket inside the platform's network.
func full(t *testing.T, status string) *platform {
	p := setup(t, "BACKUPS_ENABLED", "1", "BACKUP_KEY_SCOPED", "1", "BACKUP_BUCKET", "b", "BACKUP_REGION", "r", "BACKUP_ACCESS_KEY_ID", "k", "BACKUP_SECRET_ACCESS_KEY", "not-the-password", "PG_EGRESS_CIDR", "10.9.0.0/16")
	p.exec("UPDATE db_servers SET engine = 'pg', port = 5432, ca_cert = '" + certificate + "'")
	p.app(1, status, map[string]string{"want_db": "TRUE", "db_engine": "'pg'", "want_storage": "TRUE", "volume_size_gi": "1", "health_check_enabled": "TRUE", "replicas": "3",
		"custom_domain": "'www.example.com'", "custom_domain_status": "'active'"})
	p.database(1, "FALSE")
	p.bucket(1, "FALSE")
	p.exec("UPDATE app_storage SET endpoint = 's.example.com'") // as old rows have it
	p.Addresses = []string{"10.20.0.7", "8.8.8.8"}
	return p
}

func TestEverything(t *testing.T) {
	t.Parallel()
	p := full(t, "running")
	claim := "/api/v1/namespaces/app-1/persistentvolumeclaims/app-1-data"
	p.kube.Put(claim, kubetest.Object{"metadata": map[string]any{"name": "app-1-data"}, "status": map[string]any{"phase": "Pending"}})
	p.kube.Put(deployment, kubetest.Object{"metadata": map[string]any{"name": "app-1"}})
	p.ready()
	p.pass()
	p.status("running")
	p.is("SELECT volume_phase FROM apps", "Pending")
	o := p.kube.Get(claim)
	o["status"] = map[string]any{"phase": "Bound"}
	p.kube.Put(claim, o)
	p.kube.Calls()
	p.pass()
	p.is("SELECT volume_phase FROM apps", "Bound")
	if c := p.kube.Calls(); len(c) > 0 {
		t.Error("nothing had changed, but", c)
	}
	if n := p.kube.Get(deployment)["spec"].(map[string]any)["replicas"]; fmt.Sprint(n) != "1" {
		t.Error("a volume in", n, "places")
	}
	all := fmt.Sprint(p.kube.All())
	for _, want := range []string{"10.20.0.7/32", "10.9.0.0/16", "www.example.com", "bm90IGEg"} {
		if !strings.Contains(all, want) {
			t.Error("nothing in the cluster mentions", want)
		}
	}
	if strings.Contains(all, "8.8.8.8/32") {
		t.Error("a public address got a rule of its own")
	}

	p.exec("UPDATE apps SET restart_nonce = 'x'")
	p.kube.Put(pod, kubetest.Object{"metadata": map[string]any{"name": "p", "namespace": "app-1", "creationTimestamp": "2026-01-01T00:00:00Z"}, "status": map[string]any{"phase": "Running"},
		"spec": map[string]any{"containers": []any{map[string]any{"name": "app", "resources": map[string]any{"limits": map[string]any{"cpu": "8", "memory": "8Gi"}}}}}})
	quota := "/api/v1/namespaces/app-1/resourcequotas/app-quota"
	narrow := fmt.Sprint(p.kube.Get(quota)["spec"])
	p.pass()
	if fmt.Sprint(p.kube.Get(quota)["spec"]) == narrow {
		t.Error("no room for the new pod next to a bigger old one")
	}
	p.kube.Calls()
	p.pass()
	if c := p.kube.Calls(); len(c) > 0 {
		t.Error("the same wide quota again:", c)
	}
	p.kube.Remove(pod)
	p.pass()
	if fmt.Sprint(p.kube.Get(quota)["spec"]) != narrow {
		t.Error("the quota stayed wide")
	}
}

// A sweep that can't do its work leaves a running app as it is.
func TestSweepTroubles(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"", deployment, "/api/v1/namespaces/app-1/pods", "/api/v1/pods", "/api/v1/namespaces/app-1/persistentvolumeclaims"} {
		p := full(t, "running")
		p.Broken = [][2]any{{"connections", 1}}
		p.kube.Put(deployment, kubetest.Object{"metadata": map[string]any{"name": "app-1"}})
		p.ready()
		p.kube.Fail(func(_, at string) int { return map[bool]int{true: 500}[strings.HasPrefix(at, path)] })
		p.pass()
		p.status("running")
	}
}

// Without one of the tables nothing panics, and nothing is taken for done.
func TestDatabaseTroubles(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"apps", "app_databases", "app_storage", "app_env_vars", "app_image_history", "app_events", "app_jobs", "app_runs", "db_servers", "notification_channels", "platform_settings", "audit_log"} {
		for _, status := range []string{"pending", "running", "error"} {
			t.Run(table+"/"+status, func(t *testing.T) {
				t.Parallel()
				p := full(t, status)
				p.exec("UPDATE apps SET status_reason = 'crash_loop', rendered_hash = 'x'")
				p.step.Images = map[string]struct {
					Digest, User string
					Size         int64
				}{"example/app:v1": {"sha256:two", "10001", 1}}
				p.broken()
				p.Sizes["1"] = 1 << 40
				p.exec("ALTER TABLE " + table + " RENAME TO gone")
				failed := 0
				for _, f := range []func(context.Context) error{p.Pass, p.CheckDatabases, p.CheckBuckets, p.WatchImages, func(ctx context.Context) error { return p.CheckApp(ctx, 1) },
					func(ctx context.Context) error { return p.RotateBucket(ctx, &store.Bucket{AppID: 1, KeyID: p.key()}) }, func(ctx context.Context) error { return p.Prepare(ctx, func(string) string { return "" }) }} {
					if f(t.Context()) != nil {
						failed++
					}
				}
				if table == "apps" && failed < 3 { // the others go on with the next app
					t.Error("only", failed, "jobs noticed that there are no apps")
				}
			})
		}
	}
}

// Each trouble hits a running app during a sweep or a check of its limits. What it says is logged, and the app goes on.
func TestQuietTroubles(t *testing.T) {
	t.Parallel()
	key := func(p *platform) string {
		return map[bool]string{true: `"key"`, false: "`key`"}[p.db.Dialect == store.Postgres]
	}
	for name, x := range map[string]struct {
		do     func(*platform)
		status string
	}{
		"size":            {func(p *platform) { p.Broken = [][2]any{{"size", 1}, {"bucket size", 1}} }, "running"},
		"freeze":          {func(p *platform) { p.Broken = [][2]any{{"freeze", 1}, {"read-only", 1}}; p.Sizes["1"] = 1 << 40 }, "running"},
		"server password": {func(p *platform) { p.exec("UPDATE db_servers SET admin_password_encrypted = 'x'") }, "running"},
		"password":        {func(p *platform) { p.exec("UPDATE app_databases SET password_encrypted = 'x'"); p.Sizes["1"] = 1 << 40 }, "error"},
		"env var": {func(p *platform) {
			p.exec("INSERT INTO app_env_vars (app_id, " + key(p) + ", value_encrypted, is_secret) VALUES (1, 'A', 'x', FALSE)")
		}, "error"},
		"reference": {func(p *platform) {
			p.exec("INSERT INTO app_env_vars (app_id, " + key(p) + ", value_encrypted, is_secret) VALUES (1, 'A', '" + p.token("${{ db.nothing }}") + "', FALSE)")
		}, "running"},
		"used limits": {func(p *platform) {
			p.kube.Fail(func(_, at string) int { return map[bool]int{true: 500}[at == "/api/v1/namespaces/app-1/pods"] })
		}, "running"},
		"namespaces": {func(p *platform) {
			p.kube.Fail(func(m, at string) int {
				return map[bool]int{true: 500}[m == "GET" && strings.HasPrefix(at, "/api/v1/namespaces")]
			})
		}, "running"},
		"name": {func(p *platform) {
			p.Reconciler.inside.resolve = func(context.Context, string) ([]netip.Addr, error) { return nil, errRefused }
		}, "running"},
		"endpoint": {func(p *platform) { p.exec("UPDATE app_storage SET endpoint = 'http://%zz'") }, "running"},
		"port":     {func(p *platform) { p.exec("UPDATE app_storage SET endpoint = 'http://store:3900'") }, "running"},
		"plain":    {func(p *platform) { p.exec("UPDATE app_storage SET endpoint = 'http://store'") }, "running"},
		"volume": {func(p *platform) {
			p.kube.Fail(func(_, at string) int {
				return map[bool]int{true: 500}[strings.Contains(at, "persistentvolumeclaims/")]
			})
		}, "running"},
		"replica failure": {func(p *platform) {
			d := p.kube.Get(deployment)
			d["status"] = map[string]any{"conditions": []any{map[string]any{"type": "ReplicaFailure", "status": "True", "message": "forbidden"}}}
			p.kube.Put(deployment, d)
		}, "error"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := full(t, "running")
			p.kube.Put(deployment, kubetest.Object{"metadata": map[string]any{"name": "app-1"}})
			p.ready()
			x.do(p)
			for _, f := range []func(context.Context) error{p.CheckDatabases, p.CheckBuckets, p.Pass} {
				if err := f(t.Context()); err != nil {
					t.Error(err)
				}
			}
			p.status(x.status)
		})
	}
}

func TestLateWithoutPods(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.kube.Fail(func(string, string) int { return 500 })
	if got := p.late(t.Context(), &store.Deploy{App: &store.App{ID: 1}}); problems[got].reason != "timeout" {
		t.Errorf("%q has no message", got)
	}
}

func TestVersionsKept(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "pending", nil)
	p.pass()
	for i := range 7 {
		p.exec(fmt.Sprintf("UPDATE apps SET status = 'pending', image_digest = 'sha256:%d'", i))
		p.pass()
		p.ready()
		p.pass()
		p.status("running")
	}
	p.is("SELECT COUNT(*) FROM app_image_history", "5")
	p.is("SELECT MIN(digest) FROM app_image_history", "sha256:2") // the newest five
}

// The backups of an app that uses everything, up to the one that is made before it goes for good.
func TestBackups(t *testing.T) {
	t.Parallel()
	p := full(t, "running")
	p.exec("UPDATE apps SET volume_phase = 'Bound'")
	p.exec("INSERT INTO app_backup_config (app_id, enabled, schedule, admin_disabled, next_backup_at, db_repo_bytes, vol_repo_bytes, bucket_repo_bytes, created_at) VALUES (1, TRUE, 'daily', FALSE, '2026-01-01 00:00:00', 0, 0, 0, '2026-01-01 00:00:00')")
	tick := func() {
		t.Helper()
		if err := p.Backups.Tick(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	end := func() { // every job that is there
		for path, o := range p.kube.All() {
			if strings.Contains(path, "/jobs/") {
				o = maps.Clone(o)
				o["status"] = map[string]any{"succeeded": 1}
				p.kube.Put(path, o)
			}
		}
	}
	tick()
	const jobs = "/apis/batch/v1/namespaces/picopaas-backup/jobs/bk-1"
	if p.kube.Get(jobs) == nil || p.kube.Get("/api/v1/namespaces/picopaas-backup/secrets/bk-1") == nil {
		t.Fatal("no job:", p.kube.Calls())
	}
	rule := p.kube.Get("/apis/networking.k8s.io/v1/namespaces/picopaas-backup/networkpolicies/allow-egress-spaces")
	if text := fmt.Sprint(rule); !strings.Contains(text, "10.20.0.7/32") || strings.Contains(text, "8.8.8.8") {
		t.Error("the jobs can reach", text)
	}
	for range 4 {
		end()
		tick()
	}
	p.is("SELECT COUNT(*) FROM backup_runs WHERE status = 'succeeded'", "4") // and the volume's clean-up

	p.exec("UPDATE apps SET deleted_at = '2026-01-02 00:00:00'")
	p.kube.Put("/api/v1/namespaces/app-1", kubetest.Object{"metadata": map[string]any{"name": "app-1"}})
	p.pass()
	if p.is("SELECT COUNT(*) FROM app_databases", "1"); p.kube.Get("/api/v1/namespaces/app-1") == nil {
		t.Fatal("deleted before its last backup")
	}
	for range 4 {
		tick()
		end()
	}
	p.pass()
	p.is("SELECT COUNT(*) FROM app_databases", "0")
	p.status("deleted")
	if _, err := p.Backups.Sweep(t.Context(), time.Now()); err != nil {
		t.Error(err)
	}
}
