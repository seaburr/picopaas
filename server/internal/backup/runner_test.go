package backup

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// bucket is an object store that keeps when each object and each unfinished upload was made.
type bucket struct {
	mu      sync.Mutex
	objects map[string]time.Time
	uploads map[string]time.Time
	fail    func(method, query string) bool
	stuck   bool // refuses to delete anything
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	q := r.URL.Query()
	key, inside := strings.CutPrefix(r.URL.Path, "/the-bucket")
	if key = strings.TrimPrefix(key, "/"); !inside || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=k/") || b.fail != nil && b.fail(r.Method, r.URL.RawQuery) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	_, listsUploads := q["uploads"]
	write := func(format string, args ...any) { fmt.Fprintf(w, format, args...) }
	write("<R>")
	defer write("</R>")
	switch {
	case r.Method == http.MethodPost:
		var in struct{ Object []struct{ Key string } }
		_ = xml.NewDecoder(r.Body).Decode(&in)
		for _, o := range in.Object {
			if b.stuck {
				write("<Error><Key>%s</Key></Error>", o.Key)
			} else {
				delete(b.objects, o.Key)
			}
		}
	case r.Method == http.MethodDelete:
		delete(b.uploads, key)
	case listsUploads:
		for _, k := range slices.Sorted(maps.Keys(b.uploads)) {
			if strings.HasPrefix(k, q.Get("prefix")) {
				write("<Upload><Key>%s</Key><UploadId>u</UploadId><Initiated>%s</Initiated></Upload>", k, b.uploads[k].Format(time.RFC3339))
			}
		}
	default:
		folders, shown := map[string]bool{}, 0
		for _, k := range slices.Sorted(maps.Keys(b.objects)) {
			rest, ok := strings.CutPrefix(k, q.Get("prefix"))
			if !ok || k <= q.Get("continuation-token") {
				continue
			}
			if shown++; shown > 2 {
				write("<IsTruncated>true</IsTruncated>")
				break
			}
			if folder, _, deeper := strings.Cut(rest, "/"); deeper && q.Get("delimiter") == "/" {
				if !folders[folder] {
					write("<CommonPrefixes><Prefix>%s%s/</Prefix></CommonPrefixes>", q.Get("prefix"), folder)
				}
				folders[folder] = true
			} else {
				write("<Contents><Key>%s</Key><LastModified>%s</LastModified></Contents>", k, b.objects[k].Format(time.RFC3339))
			}
			if shown == 2 {
				write("<NextContinuationToken>%s</NextContinuationToken>", k)
			}
		}
	}
}

type world struct {
	*Cluster
	kube   *kubetest.Server
	bucket *bucket
	rule   manifests.M
}

func cluster(t testing.TB, env ...string) *world {
	w := &world{kube: kubetest.New(t), bucket: &bucket{objects: map[string]time.Time{}, uploads: map[string]time.Time{}}}
	srv := httptest.NewServer(w.bucket)
	t.Cleanup(srv.Close)
	cfg := load(t, append([]string{"BACKUP_ENDPOINT", srv.URL}, env...)...)
	cfg.Work.Backup.PathStyle = true
	w.Cluster = &Cluster{Kube: kube.New(w.kube.URL), Config: cfg, Policy: func(context.Context) (manifests.M, bool) { return w.rule, w.rule != nil }}
	return w
}

const (
	jobsAt    = "/apis/batch/v1/namespaces/picopaas-backup/jobs/"
	secretsAt = "/api/v1/namespaces/picopaas-backup/secrets/"
	podsAt    = "/api/v1/namespaces/picopaas-backup/pods/"
)

func TestJobInCluster(t *testing.T) {
	t.Parallel()
	c, ctx := cluster(t), t.Context()
	j := &Job{Name: "bk-1", RunID: 1, Namespace: Namespace, Env: vars{"MODE": "backup"}, Deadline: time.Minute}
	status := func(want Ended) {
		t.Helper()
		if got, err := c.Status(ctx, Namespace, "bk-1"); err != nil || got.State != want.State || got.Error != want.Error || amount(got.Result, "bytes") != amount(want.Result, "bytes") {
			t.Errorf("status %+v, %v, not %+v", got, err, want)
		}
	}
	status(Ended{State: "missing"})
	if got, err := c.Status(ctx, Namespace, ""); err != nil || got.State != "missing" {
		t.Error("a run without a job:", got, err)
	}
	if err := c.Start(ctx, j); err != nil {
		t.Fatal(err)
	}
	status(Ended{State: "running"})
	if c.Start(ctx, j) == nil || c.kube.Get(secretsAt+"bk-1") == nil {
		t.Error("the same job twice")
	}
	job := func(status map[string]any) {
		o := maps.Clone(c.kube.Get(jobsAt + "bk-1"))
		o["status"] = status
		c.kube.Put(jobsAt+"bk-1", o)
	}
	gone := func(reason string) map[string]any {
		return map[string]any{"conditions": []any{map[string]any{"type": "Failed", "status": "True", "reason": reason}}}
	}
	job(map[string]any{"succeeded": 1})
	status(Ended{State: "succeeded"})
	c.kube.Put(podsAt+"p", kubetest.Object{"metadata": map[string]any{"name": "p", "labels": map[string]any{"job-name": "bk-1"}}})
	c.kube.Log(Namespace, "p", "backup", false, "x\nPICOPAAS_RESULT {\"bytes\": 5}\n")
	status(Ended{State: "succeeded", Result: pyjson.Obj{{K: "bytes", V: int64(5)}}})
	job(gone("DeadlineExceeded"))
	status(Ended{State: "failed", Error: tooLong})
	job(gone("BackoffLimitExceeded"))
	status(Ended{State: "failed", Error: "the backup job failed"})
	c.kube.Log(Namespace, "p", "backup", false, "PICOPAAS_ERROR  one \nPICOPAAS_ERROR two\n")
	status(Ended{State: "failed", Error: "two"})

	if err := c.Cleanup(ctx, Namespace, "bk-1"); err != nil || c.kube.Get(jobsAt+"bk-1") != nil || c.kube.Get(secretsAt+"bk-1") != nil {
		t.Error("something is left:", err)
	}
	if err := c.Cleanup(ctx, Namespace, "bk-1"); err != nil {
		t.Error("nothing to remove is fine:", err)
	}
	c.kube.Fail(func(method, path string) int {
		return map[bool]int{true: 500}[method == "POST" && strings.HasSuffix(path, "/jobs")]
	})
	if err := c.Start(ctx, j); err == nil || c.kube.Get(secretsAt+"bk-1") != nil {
		t.Error("credentials without a job:", err)
	}
	c.kube.Fail(func(string, string) int { return 500 })
	if _, err := c.Status(ctx, Namespace, "bk-1"); err == nil {
		t.Error("no answer isn't the same as no job")
	}
	if c.Cleanup(ctx, Namespace, "bk-1") == nil || c.Start(ctx, j) == nil {
		t.Error("no error from a cluster that refuses everything")
	}
}

func TestAllowStore(t *testing.T) {
	t.Parallel()
	c := cluster(t)
	const at = "/apis/networking.k8s.io/v1/namespaces/picopaas-backup/networkpolicies/allow-egress-spaces"
	step := func(want int) {
		t.Helper()
		if err := c.AllowStore(t.Context()); err != nil || len(c.kube.Calls()) != want {
			t.Error("not", want, "changes:", err)
		}
	}
	step(0)
	c.rule = manifests.M{"to": []any{"a"}}
	step(1)
	step(0)
	c.rule = manifests.M{"to": []any{"b"}}
	c.kube.Fail(func(string, string) int { return 500 })
	if c.AllowStore(t.Context()) == nil {
		t.Error("no error")
	}
	c.kube.Calls()
	c.kube.Fail(nil)
	step(1)
	if c.kube.Get(at) == nil {
		t.Error("the policy is somewhere else")
	}
}

func TestSweepCluster(t *testing.T) {
	t.Parallel()
	c, ctx := cluster(t), t.Context()
	old, now := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339)
	put := func(at, name, created string, more map[string]any) {
		labels := map[string]any{jobLabel: "1"}
		maps.Copy(labels, more)
		c.kube.Put(at+name, kubetest.Object{"metadata": map[string]any{"name": name, "labels": labels, "creationTimestamp": created}})
	}
	fill := func() {
		for _, at := range []string{jobsAt, secretsAt} {
			put(at, "bk-1", old, nil)
			put(at, "bk-2", old, nil)
			put(at, "bk-3", now, nil)
		}
		put(podsAt, "bk-1-x", old, map[string]any{"job-name": "bk-1"})
		put(podsAt, "bk-2-x", old, map[string]any{"job-name": "bk-2"})
		c.kube.Put(secretsAt+"other", kubetest.Object{"metadata": map[string]any{"name": "other", "creationTimestamp": old}})
	}
	fill()
	active := map[string]bool{"bk-1": true}
	if got, err := c.SweepOrphans(ctx, []string{"app-1", Namespace}, active, 15*time.Minute, 2); err != nil || got != (Swept{Jobs: 1, Secrets: 1}) {
		t.Errorf("no more than two: %+v, %v", got, err)
	}
	if got, err := c.SweepOrphans(ctx, []string{Namespace}, active, 15*time.Minute, 50); err != nil || got != (Swept{Pods: 1}) {
		t.Errorf("the pod: %+v, %v", got, err)
	}
	fill()
	if n, err := c.SweepSecrets(ctx, Namespace, active); err != nil || n != 2 || c.kube.Get(secretsAt+"bk-1") == nil || c.kube.Get(secretsAt+"other") == nil {
		t.Error("secrets:", n, err)
	}
	fill()
	c.kube.Fail(func(method, path string) int {
		return map[bool]int{true: 500}[method == "DELETE" && strings.Contains(path, "/jobs/")]
	})
	if got, err := c.SweepOrphans(ctx, []string{Namespace}, active, 15*time.Minute, 50); err == nil || got != (Swept{Secrets: 1, Pods: 1}) {
		t.Errorf("one kind fails, the others don't: %+v, %v", got, err)
	}
	c.kube.Fail(func(string, string) int { return 403 }) // it may not look into every namespace
	if got, err := c.SweepOrphans(ctx, []string{"app-9"}, active, 0, 50); err != nil || got != (Swept{}) {
		t.Errorf("%+v, %v", got, err)
	}
	c.kube.Fail(func(method, _ string) int { return map[bool]int{true: 500}[method == "DELETE"] })
	if _, err := c.SweepSecrets(ctx, Namespace, nil); err == nil {
		t.Error("no error")
	}
}

func TestBucket(t *testing.T) {
	t.Parallel()
	c, ctx := cluster(t), t.Context()
	old, now := time.Now().Add(-48*time.Hour), time.Now()
	c.bucket.objects = map[string]time.Time{"exports/1/1.sql.gz": old, "exports/1/2.sql.gz": old, "exports/1/3.sql.gz": now, "exports/2/4.tar.gz": old, "backups/apps/7/db/config": old, "backups/apps/7/db/keys/a": old,
		"backups/apps/12/db/config": old, "backups/apps/x/db/config": old, "backups/apps/99999999999/db/config": old}
	c.bucket.uploads = map[string]time.Time{"exports/1/9.sql.gz": old, "exports/1/8.sql.gz": now, "backups/apps/7/db/data": old, "other/a": old}
	if ids, err := c.Repositories(ctx); err != nil || !slices.Equal(slices.Compact(slices.Sorted(slices.Values(ids))), []int64{7, 12}) {
		t.Error("repositories:", ids, err)
	}
	if n, err := c.AbortUploads(ctx, day, 1); n != 1 || err != nil {
		t.Error("one upload at most:", n, err)
	}
	if n, err := c.AbortUploads(ctx, day, 50); n != 1 || err != nil || len(c.bucket.uploads) != 2 {
		t.Error("uploads:", n, err, c.bucket.uploads)
	}
	if gone, err := c.SweepExports(ctx, time.Hour); err != nil || len(gone) != 3 || len(c.bucket.objects) != 6 {
		t.Error("exports:", gone, err)
	}
	if to, err := c.Link(ctx, "exports/1/3.sql.gz", "a.sql.gz", time.Minute); err != nil || !strings.Contains(to, "/the-bucket/exports/1/3.sql.gz?") || !strings.Contains(to, "a.sql.gz%22") {
		t.Error(to, err)
	}
	for _, key := range []string{"backups/apps/7/db/config", "exports/../backups/apps/7", ""} {
		if c.DeleteExports(ctx, []string{"exports/1/3.sql.gz", key}) == nil || len(c.bucket.objects) != 6 {
			t.Error("deleted", key)
		}
	}
	c.bucket.stuck = true
	if c.DeleteExports(ctx, []string{"exports/1/3.sql.gz"}) == nil {
		t.Error("it's still there")
	}
	c.bucket.uploads["exports/z"] = old
	c.bucket.fail = func(method, _ string) bool { return method != http.MethodGet }
	_, err := c.AbortUploads(ctx, day, 50)
	if err == nil || c.DeleteExports(ctx, []string{"exports/1/3.sql.gz"}) == nil {
		t.Error("no error where nothing can be changed")
	}
	c.bucket.fail = func(string, string) bool { return true }
	_, err1 := c.AbortUploads(ctx, day, 50)
	_, err2 := c.SweepExports(ctx, day)
	_, err3 := c.Repositories(ctx)
	if err1 == nil || err2 == nil || err3 == nil {
		t.Error("no error where nothing can be listed:", err1, err2, err3)
	}

	mixed := cluster(t, "BACKUP_PREFIX", "exports/") // then a sweep would delete the backups
	mixed.bucket.objects["exports/apps/1/db/config"] = old
	_, err1 = mixed.AbortUploads(ctx, 0, 50)
	_, err2 = mixed.SweepExports(ctx, 0)
	if err3 = mixed.DeleteExports(ctx, []string{"exports/apps/1/db/config"}); !errors.Is(errors.Join(err1, err2, err3), errUnsafe) || err1 == nil || err2 == nil || err3 == nil || len(mixed.bucket.objects) != 1 {
		t.Error("exports among the repositories:", err1, err2, err3)
	}
}

// What a job prints comes from programs that read an app's data, so it can be anything.
func FuzzReport(f *testing.F) {
	id := strings.Repeat("0a", 32)
	for _, s := range []string{"PICOPAAS_RESULT {\"bytes\": 1}", "PICOPAAS_RESULT {\"repo_bytes\": 1e400, \"used_bytes\": -1}\nPICOPAAS_FORGOTTEN " + id + " " + id, "PICOPAAS_ERROR password=x https://a/b /a/b/c",
		"PICOPAAS_RESULT [", "PICOPAAS_ERROR \xff\nPICOPAAS_RESULT {\"snapshot_id\": \"\\ud800\"}"} {
		f.Add(s)
	}
	visible := regexp.MustCompile(`(?i)[a-z0-9_]://\S`)
	f.Fuzz(func(t *testing.T, output string) {
		for _, state := range []string{"succeeded", "failed", "running"} {
			got := endedOf(state, strings.Split(output, "\n"), false)
			if state == "failed" && got.Error == "" || state != "failed" && got.Error != "" || state != "succeeded" && got.Result != nil {
				t.Fatalf("%s: %+v", state, got)
			}
			for _, k := range []string{"bytes", "repo_bytes", "used_bytes"} {
				if n := amount(got.Result, k); n.Int64 < 0 {
					t.Fatal(k, n)
				}
			}
			if w := word(got.Result, "snapshot_id"); utf8.RuneCountInString(w.String) > 64 {
				t.Fatal(w)
			}
			shown := Redact(got.Error, "the-bucket")
			if utf8.RuneCountInString(shown) > shownText || strings.ContainsAny(shown, "\n\r\t") || strings.Contains(shown, "the-bucket") || visible.MatchString(shown) {
				t.Fatalf("%q", shown)
			}
		}
	})
}
