package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// hookToken is the deploy hook of app 50, which user 2 made.
var hookToken = security.HookPrefix + strings.Repeat("0", 64)

// deployed gives app 50 a pod, a database, a bucket, versions, samples, backups and two events, the second one dismissed. It also
// has job 1, run 1 which failed, notification channel 2 and a deploy hook.
func (c *client) deployed() {
	c.t.Helper()
	seal := func(s string) string {
		token, err := c.api.secrets.Encrypt(s)
		if err != nil {
			c.t.Fatal(err)
		}
		return token
	}
	secret := seal("not-the-password")
	c.exec("UPDATE apps SET want_db = TRUE, want_storage = TRUE, image = 'reg.example.com/app:1', image_digest = 'sha256:new', image_update_error = 'It is gone.' WHERE id = 50")
	c.exec("INSERT INTO db_servers (id, name, host, port, admin_user, admin_password_encrypted, status, engine, max_databases, created_at) "+
		"VALUES (1, 'main', 'db', 3306, 'x', ?, 'active', 'mysql', 50, '2026-01-01 00:00:00')", secret)
	c.exec("INSERT INTO app_databases (app_id, db_server_id, db_name, db_user, password_encrypted, size_bytes, over_quota, created_at) "+
		"VALUES (50, 1, 'app_50', 'u50', ?, 1, FALSE, '2026-01-01 00:00:00')", secret)
	c.exec("INSERT INTO app_storage (app_id, bucket, endpoint, region, access_key, secret_key_encrypted, size_bytes, over_quota, created_at) "+
		"VALUES (50, 'pp-50', 'https://s3.example.com', 'atl1', 'first-key', ?, 1, FALSE, '2026-01-01 00:00:00')", secret)
	for i, kind := range []string{"oom", "crashed"} {
		c.exec("INSERT INTO app_events (id, app_id, at, kind, message, dedupe_key, dismissed_at) VALUES (?, 50, ?, ?, 'Oh.', ?, ?)", i+1, []any{store.Now(), "2026-01-01 00:00:00"}[i], kind, kind,
			[]any{nil, "2026-01-01 00:00:00"}[i])
	}
	for i, digest := range []string{"sha256:old", "sha256:new"} {
		c.exec("INSERT INTO app_image_history (app_id, digest, image_ref, run_as_uid, created_at) VALUES (50, ?, ?, ?, ?)", digest, fmt.Sprintf("reg.example.com/app:%d", i), i+7, fmt.Sprintf("2026-01-0%d 00:00:00", i+1))
	}
	c.exec("INSERT INTO app_metric_samples (app_id, ts, cpu_m, mem_mi, pods, per_pod) VALUES (50, '2026-01-01 00:00:00', 5, 7, 1, '{\"web\": [5, 7]}')")
	c.exec("INSERT INTO app_env_vars (app_id, `key`, value_encrypted, is_secret) VALUES (50, 'PEER', ?, FALSE)", seal("https://host-51.picopaas.xyz https://host-60.picopaas.xyz"))
	c.exec("INSERT INTO app_jobs (app_id, name, schedule, command, enabled, pending_delete, source, created_at) VALUES (50, 'nightly', '0 3 * * *', '[\"sh\", \"-c\", \"x\"]', TRUE, FALSE, " +
		"'user', '2026-01-01 00:00:00')")
	c.exec("INSERT INTO app_runs (app_id, command, deadline_seconds, exit_code, result_reason, created_at) VALUES (50, '[\"true\"]', 600, 3, 'exit code 3', '2026-01-01 00:00:00')")
	c.exec("INSERT INTO notification_channels (app_id, kind, name, url_encrypted, url_host, secret_encrypted, events, enabled, created_at) "+
		"VALUES (50, 'webhook', 'ops', ?, 'hooks.example.com', ?, '[\"crash\", \"oom\"]', TRUE, '2026-01-01 00:00:00')", seal("https://hooks.example.com/in/not-the-token"), secret)
	c.hooked()
	c.services.Names = map[string][]string{"hooks.example.com": {"93.184.215.14"}, "inside.example.com": {"10.0.0.1"}}
	if c.db.Dialect == store.Postgres {
		c.text("SELECT setval(pg_get_serial_sequence('app_events', 'id'), 1000)")
	}
	c.services.Sizes["50"] = 1000
	c.services.Files["50"] = map[string]int64{"a/1": 10, "a/2": 20, "b": 30}
	c.pod("web", "2026-01-01T00:00:00Z", "Running")
	c.cluster.Log("app-50", "web", "app", false, "hello\n")
}

// hooked gives app 50 its deploy hook back.
func (c *client) hooked() {
	c.exec("UPDATE apps SET deploy_hook_hash = ?, deploy_hook_prefix = 'pp_dh_000000', deploy_hook_created_at = '2026-01-01 00:00:00', deploy_hook_created_by = 2 WHERE id = 50",
		security.HashAPIKey(hookToken))
}

func (c *client) pod(name, created, phase string) {
	c.cluster.Put("/api/v1/namespaces/app-50/pods/"+name, kubetest.Object{"metadata": kubetest.Object{"name": name, "namespace": "app-50", "creationTimestamp": created, "labels": kubetest.Object{"app": "app-50", "pod-template-hash": "h1"}},
		"spec":   kubetest.Object{"containers": []any{kubetest.Object{"name": "app"}}},
		"status": kubetest.Object{"phase": phase, "conditions": []any{kubetest.Object{"type": "Ready", "status": "True"}}, "containerStatuses": []any{kubetest.Object{"name": "app", "ready": true, "state": kubetest.Object{"running": kubetest.Object{"startedAt": created}}}}}})
}

// running is a server whose app 50 is deployed; two and the admin share its project.
func running(t *testing.T) (c *client, admin, two string) {
	c, admin, two = writers(t, nil)
	c.deployed()
	return c, admin, two
}

func (c *client) audited(action string) string {
	return c.text("SELECT COALESCE(MAX(detail), 'nothing') FROM audit_log WHERE action = ?", action)
}

// TestRotation: the new secrets are stored encrypted, are said nowhere, and the app is deployed with them.
func TestRotation(t *testing.T) {
	c, _, two := running(t)
	var logged bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(old)
	stored := func(q string) string {
		plain, err := c.api.secrets.Decrypt(c.text(q))
		if err != nil {
			t.Fatal(err)
		}
		return plain
	}
	for target, q := range map[string]string{"db": "SELECT password_encrypted FROM app_databases WHERE app_id = 50", "storage": "SELECT secret_key_encrypted FROM app_storage WHERE app_id = 50"} {
		c.exec("UPDATE apps SET status = 'running', error_count = 3 WHERE id = 50")
		before := c.text(q)
		w := c.want(200, c.do("POST", "/apps/50/rotate-credentials", `{"target":"`+target+`"}`, "Cookie", two))
		if c.text(q) == before {
			t.Errorf("%s kept its secret", target)
		}
		secret := stored(q)
		if strings.Contains(w.Body.String(), secret) || strings.Contains(logged.String(), secret) || c.audited("app.rotate") == "nothing" || strings.Contains(c.audited("app.rotate"), secret) {
			t.Errorf("%s: the secret was told, or the change isn't in the audit log", target)
		}
		if got := c.text("SELECT CONCAT(status, ' ', error_count) FROM apps WHERE id = 50"); got != "pending 0" {
			t.Errorf("%s: the app is %s", target, got)
		}
	}
	if got := c.text("SELECT access_key FROM app_storage WHERE app_id = 50"); got != "key-1" {
		t.Error(got)
	}
	if calls := c.services.Calls(); !slices.Contains(calls, "set_password 50") || !slices.Contains(calls, "rotate_key 50") || !slices.Contains(calls, "revoke_other_keys 50 key-1") {
		t.Error(calls)
	}

	// what fails outside leaves the old secret in place
	c.services.Broken = []string{"set_password 50", "rotate_key 50"}
	for target, q := range map[string]string{"db": "SELECT password_encrypted FROM app_databases WHERE app_id = 50", "storage": "SELECT access_key FROM app_storage WHERE app_id = 50"} {
		before := c.text(q)
		c.want(502, c.do("POST", "/apps/50/rotate-credentials", `{"target":"`+target+`"}`, "Cookie", two))
		if c.text(q) != before {
			t.Errorf("%s: a secret was stored that doesn't work", target)
		}
	}
}

// TestRotationThatCannotBeStored: when the platform's database refuses the new secret, the app's old one goes on working.
func TestRotationThatCannotBeStored(t *testing.T) {
	storetest.SQLiteOnly(t) // for the trigger; the code is the same on every database
	c, _, two := running(t)
	for target, table := range map[string]string{"db": "app_databases", "storage": "app_storage"} {
		c.services.Calls()
		c.exec("CREATE TRIGGER refuse BEFORE UPDATE ON " + table + " BEGIN SELECT RAISE(ABORT, 'refused'); END")
		w := c.do("POST", "/apps/50/rotate-credentials", `{"target":"`+target+`"}`, "Cookie", two)
		c.exec("DROP TRIGGER refuse")
		want := map[string]string{"db": "", "storage": "rotate_key 50,delete_key 0 key-1"}[target]
		if got := strings.Join(c.services.Calls(), ","); w.Code != 502 || got != want {
			t.Errorf("%s: status %d, calls %q", target, w.Code, got)
		}
		if got := c.text("SELECT status FROM apps WHERE id = 50"); got != "running" {
			t.Errorf("%s: the app is %s", target, got)
		}
	}
}

func TestDeletingFiles(t *testing.T) {
	c, _, two := running(t)
	del := func(body string) string {
		return c.want(200, c.do("POST", "/apps/50/storage/delete", body, "Cookie", two)).Body.String()
	}
	if got := del(`{"prefix":"a/"}`); got != `{"deleted":2,"size_bytes":30,"truncated":false,"over_quota":false}` {
		t.Error(got)
	}
	if got := c.audited("app.storage.delete"); got != "prefix=a/ deleted=2" {
		t.Error(got)
	}
	// below the limit again: the app may write at once
	c.exec("UPDATE app_storage SET over_quota = TRUE WHERE app_id = 50")
	c.services.Calls()
	del(`{"all":true}`)
	if got := c.services.Calls(); !slices.Contains(got, "set_read_only 50 false") || c.text("SELECT CASE WHEN over_quota THEN 'over' ELSE 'fine' END FROM app_storage WHERE app_id = 50") != "fine" {
		t.Error(got)
	}
	// more files than one request deletes
	many := map[string]int64{}
	for i := range deleteMax + 1 {
		many[fmt.Sprint("f/", i)] = 1
	}
	c.services.Files["50"] = many
	if got := del(`{"all":true}`); !strings.HasPrefix(got, `{"deleted":5000,"size_bytes":1,"truncated":true`) {
		t.Error(got)
	}
	c.services.Broken = []string{"bucket_size_bytes 50"}
	c.want(502, c.do("POST", "/apps/50/storage/delete", `{"all":true}`, "Cookie", two))
}

// TestNewLimitsCountAtOnce: also when the services don't answer, the limit is saved and the next check applies it.
func TestNewLimitsCountAtOnce(t *testing.T) {
	c, admin, two := running(t)
	c.exec("UPDATE app_storage SET over_quota = FALSE WHERE app_id = 50")
	c.services.Files["50"]["big"] = 30 << 20
	over := func() string {
		return c.text("SELECT CASE WHEN over_quota THEN 'over' ELSE 'fine' END FROM app_storage WHERE app_id = 50")
	}
	c.services.Broken = []string{"bucket_size_bytes 50", "db_size_bytes 50", "set_user_connection_limit 50"}
	c.want(200, c.do("PATCH", "/admin/apps/50/resources", `{"storage_quota_mb":20,"db_max_connections":3}`, "Cookie", admin))
	if got := over(); got != "fine" {
		t.Error("nothing was measured, but the bucket is", got)
	}
	c.services.Broken = nil
	c.want(200, c.do("PATCH", "/apps/50", `{"resources":{"storage_quota_mb":19}}`, "Cookie", two))
	if got := over(); got != "over" {
		t.Error("the bucket is", got)
	}
}

func TestWithoutAnObjectStore(t *testing.T) {
	c, _, two := running(t)
	c.api.work.Objects = nil
	for _, call := range [][3]string{{"GET", "/apps/50/storage/usage", ""}, {"POST", "/apps/50/storage/delete", `{"all":true}`}, {"POST", "/apps/50/storage/presign", `{"method":"GET","key":"a"}`}} {
		c.want(502, c.do(call[0], call[1], call[2], "Cookie", two))
	}
}

func TestLinkLimit(t *testing.T) {
	var l linkLimit
	for i := range linksPerMinute {
		if !l.allow(1) {
			t.Fatalf("link %d was refused", i)
		}
	}
	if l.allow(1) || !l.allow(2) {
		t.Error("the limit is for each user")
	}
	for i := range l.hit[1][:3] {
		l.hit[1][i] = time.Now().Add(-61 * time.Second)
	}
	for i := range 4 {
		if got := l.allow(1); got != (i < 3) {
			t.Errorf("link %d after three have aged: %v", i, got)
		}
	}
}

// TestVersionsInARace: an app that is suspended while a request waits stays as it is.
func TestVersionsInARace(t *testing.T) {
	for _, call := range []struct {
		path string
		want int
	}{{"/apps/50/restart", 409}, {"/apps/50/check-image", 200}} {
		c, _, two := running(t)
		c.api.work.Images = slowImages{knownImages, func() { c.exec("UPDATE apps SET status = 'suspended', suspended_via = 'admin' WHERE id = 50") }}
		w := c.do("POST", call.path, "", "Cookie", two)
		if w.Code != call.want || c.text("SELECT CONCAT(status, ' ', COALESCE(restart_nonce, '-')) FROM apps WHERE id = 50") != "suspended -" {
			t.Errorf("%s: %d %s", call.path, w.Code, w.Body)
		}
	}
}

func TestRollback(t *testing.T) {
	c, _, two := running(t)
	c.exec("UPDATE apps SET status = 'error', error_count = 4 WHERE id = 50")
	c.want(200, c.do("POST", "/apps/50/rollback", `{"digest":"sha256:old"}`, "Cookie", two))
	if got := c.text("SELECT CONCAT(image, ' ', image_digest, ' ', run_as_uid, ' ', rejected_digest, ' ', status, ' ', error_count) FROM apps WHERE id = 50"); got != "reg.example.com/app:0 sha256:old 7 sha256:new pending 0" {
		t.Error(got)
	}
	if got := c.audited("app.rollback"); got != "sha256:new -> sha256:old" {
		t.Error(got)
	}
}

func TestRunningSince(t *testing.T) {
	c, _, two := running(t)
	since := func() string {
		_, rest, _ := strings.Cut(c.want(200, c.do("GET", "/apps/50", "", "Cookie", two)).Body.String(), `"running_since":`)
		return strings.SplitN(rest, ",", 2)[0]
	}
	c.pod("done", "2025-01-01T00:00:00Z", "Succeeded")
	if got := since(); got != `"2026-01-01T00:00:00Z"` {
		t.Error(got)
	}
	c.cluster.Fail(func(string, string) int { return 500 })
	c.connect(c.api.cfg, c.db) // which has asked nothing yet
	if got := since(); got != "null" {
		t.Error("the page needs the cluster:", got)
	}
}

// slowCluster answers when it is told to.
type slowCluster struct {
	*kube.Client
	next chan *kube.Logs
}

func (s slowCluster) PodLogs(ctx context.Context, _ string, _ int, _ string) (*kube.Logs, error) {
	select {
	case l := <-s.next:
		if l == nil {
			return nil, errors.New("no")
		}
		return l, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestLogReader(t *testing.T) {
	ctx, k := context.Background(), logKey{"app-1", 10, ""}
	l, c := newLogReader(), slowCluster{next: make(chan *kube.Logs, 20)}
	l.wait = 30 * time.Millisecond
	read := func() string {
		logs, at, stale, err := l.read(ctx, c, k)
		if err != nil || logs == nil {
			return fmt.Sprint("nothing ", at.IsZero(), stale, err)
		}
		return fmt.Sprint(logs.Lines, stale)
	}
	if got := read(); got != "nothing truefalse<nil>" && got != "nothing true false <nil>" {
		t.Errorf("%q", got)
	}
	c.next <- &kube.Logs{Lines: []string{"late"}} // the read that nobody waits for any more
	for range 100 {
		if e, _ := l.last(k); e != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := read(); got != "[late] true" {
		t.Errorf("a slow cluster: %q", got)
	}
	c.next <- nil // for the read before
	c.next <- &kube.Logs{Lines: []string{"now"}}
	for range 100 {
		if len(l.slots) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := read(); got != "[now] false" && got != "[now] true" {
		t.Errorf("%q", got)
	}
	c.next <- nil
	if got := read(); got != "[now] true" {
		t.Errorf("a failing cluster: %q", got)
	}

	for range logReads {
		l.slots <- struct{}{}
	}
	if got := read(); got != "[now] true" {
		t.Errorf("too many readers: %q", got)
	}
	l.kept[k].at = time.Now().Add(-logsKeptFor - time.Second)
	if e, _ := l.last(k); e != nil || l.size != 0 || len(l.kept) != 0 {
		t.Error("old logs are kept", l.size)
	}
	for range logReads {
		<-l.slots
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, err := l.read(gone, c, k); !errors.Is(err, context.Canceled) {
		t.Error("nobody is waiting:", err)
	}
	c.next <- nil
}

func TestLogReaderForgets(t *testing.T) {
	l := newLogReader()
	big := &kube.Logs{Lines: []string{strings.Repeat("x", 1<<20)}, Sections: []kube.Section{{Lines: []string{strings.Repeat("x", 1<<20)}}}}
	key := func(i int) logKey { return logKey{fmt.Sprint("app-", i), 1, ""} }
	for i := range 6 {
		l.keep(key(i), big)
		l.last(key(0)) // in use
	}
	if first, _ := l.last(key(0)); first == nil || l.kept[key(1)] != nil || l.size > logsKeptSize || len(l.kept) != 3 {
		t.Errorf("%d kept, %d bytes", len(l.kept), l.size)
	}
	l.keep(key(0), &kube.Logs{Lines: []string{strings.Repeat("x", logsKeptSize)}})
	if len(l.kept) != 3 {
		t.Error("one app's logs took everybody's place")
	}
	l = newLogReader()
	for i := range logsKept + 5 {
		l.keep(key(i), &kube.Logs{})
	}
	if len(l.kept) != logsKept || l.size != 256*logsKept {
		t.Errorf("%d kept, %d bytes", len(l.kept), l.size)
	}
}

func TestBackupState(t *testing.T) {
	ago := func(h int) store.Time { return store.At(time.Now().Add(-time.Duration(h) * time.Hour)) }
	failed := store.PartBackup{}
	failed.Status.String, failed.Status.Valid = "failed", true
	for want, list := range map[string][]store.Backups{
		"disabled": {{}, {Enabled: true, Locked: true, Schedule: "daily"}, {Enabled: true, Schedule: "off"}},
		"failing":  {{Enabled: true, Status: failed.Status}, {Enabled: true, Database: failed}, {Enabled: true, Volume: failed}, {Enabled: true, Bucket: failed}},
		"stale":    {{Enabled: true, Schedule: "daily", Succeeded: ago(37)}, {Enabled: true, Schedule: "weekly", Succeeded: ago(24*8 + 1)}, {Enabled: true, CreatedAt: ago(37)}},
		"pending":  {{Enabled: true, CreatedAt: ago(1)}},
		"ok":       {{Enabled: true, Succeeded: ago(35)}, {Enabled: true, Schedule: "weekly", Succeeded: ago(24 * 7)}},
	} {
		for i := range list {
			if got := backupState(&list[i]); got != want {
				t.Errorf("%s %d: %s", want, i, got)
			}
		}
	}
}

// TestWiringShowsNoSecrets: neither what an env var says nor an app that the caller can't see.
func TestWiringShowsNoSecrets(t *testing.T) {
	c, admin, two := running(t)
	c.api.cfg.BackupsOn = true
	c.exec("INSERT INTO app_backup_config (app_id, enabled, admin_disabled, schedule, created_at, db_repo_bytes, vol_repo_bytes, bucket_repo_bytes) VALUES (50, TRUE, FALSE, 'daily', ?, 1, 2, 3)", store.Now())
	see := func(who string) string {
		return c.want(200, c.do("GET", "/apps/50/wiring", "", "Cookie", who)).Body.String()
	}
	if got := see(two); strings.Contains(got, "app:51") || !strings.Contains(got, `"id":"app:60"`) || strings.Contains(got, "fifty-token") || !strings.Contains(got, `"id":"backups","kind":"backups"`) || !strings.Contains(got, `"used_bytes":6`) {
		t.Error(got)
	}
	if got := see(admin); !strings.Contains(got, `"id":"app:51"`) {
		t.Error(got)
	}
	c.exec("UPDATE app_env_vars SET is_secret = TRUE WHERE app_id = 50")
	if got := see(admin); strings.Contains(got, "references") {
		t.Error("a secret's value shows in the diagram")
	}
}

func TestDismissingAlerts(t *testing.T) {
	c, _, two := running(t)
	first := c.want(200, c.do("POST", "/apps/50/events/1/dismiss", "", "Cookie", two)).Body.String()
	if again := c.want(200, c.do("POST", "/apps/50/events/1/dismiss", "", "Cookie", two)).Body.String(); again != first {
		t.Errorf("%s then %s", first, again)
	}
	c.want(404, c.do("POST", "/apps/20/events/1/dismiss", "", "Cookie", two)) // another app's event
	c.exec("UPDATE app_events SET dismissed_at = NULL")
	c.want(200, c.do("POST", "/apps/50/alerts/event/dismiss", "", "Cookie", two))
	if got := c.text("SELECT COUNT(*) FROM app_events WHERE dismissed_at IS NULL"); got != "1" {
		t.Error(got, "events left")
	}
	a, err := store.FindApp(context.Background(), c.db, "id = ?", 50)
	if err != nil {
		t.Fatal(err)
	}
	c.exec("UPDATE apps SET image_update_error = 'Another one.' WHERE id = 50")
	if err := store.DismissUpdateError(context.Background(), c.db, a); err != nil {
		t.Fatal(err)
	}
	if got := c.text("SELECT CASE WHEN image_update_error_dismissed THEN 'hidden' ELSE 'shown' END FROM apps WHERE id = 50"); got != "shown" {
		t.Error("a new message was hidden with the old one")
	}
}

// FuzzFileKey: a name that is accepted stays inside the bucket and can be sent as it is, and checking it again changes nothing.
func FuzzFileKey(f *testing.F) {
	for _, s := range append([]string{"a", "a//b", "/a", "a/../b", "e\u0301", "\u2024.", "a/\u0085", strings.Repeat("x", 513)}, payloads...) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		key, problem := fileKey(s)
		if problem != "" {
			return
		}
		if key == "" || key[0] == '/' || strings.Contains(key, "..") || strings.Contains(key, "//") || strings.ContainsAny(key, "\\\r\n\x00") {
			t.Errorf("%q became %q", s, key)
		}
		if again, problem := fileKey(key); again != key || problem != "" {
			t.Errorf("%q became %q, then %q %s", s, key, again, problem)
		}
	})
}

// FuzzPerPod: whatever the column holds, the page gets an answer that is JSON.
func FuzzPerPod(f *testing.F) {
	for _, s := range []string{"", "null", "[]", `{"a":[1,2]}`, `{"a":[1.5,true]}`, `{"a":[1e400,2]}`, `{"a":[-1e18,2],"a":[1]}`, `{"a":{"b":1}}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if out, err := pyjson.Marshal(perPod(sql.NullString{String: s, Valid: true}), pyjson.Options{}); err != nil || !json.Valid(out) {
			t.Errorf("%q became %q", s, out)
		}
	})
}
