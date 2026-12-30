package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	cronPath = "/apis/batch/v1/namespaces/app-50/cronjobs/pp-cron-"
	jobPath  = "/apis/batch/v1/namespaces/app-50/jobs/"
)

// firing puts a Job into the cluster: one of a scheduled job, or a run.
func (c *client) firing(name, kind string, ref int, created string, status kubetest.Object) {
	c.cluster.Put(jobPath+name, kubetest.Object{"metadata": kubetest.Object{"name": name, "namespace": "app-50", "creationTimestamp": created,
		"labels": kubetest.Object{"picopaas.io/job": kind, "picopaas.io/job-id": fmt.Sprint(ref)}}, "status": status})
}

func (c *client) spec(path string) kubetest.Object {
	c.t.Helper()
	o := c.cluster.Get(path)
	if o == nil {
		c.t.Fatal("the cluster has no", path)
	}
	return o["spec"].(map[string]any)
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) (out T) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err, w.Body)
	}
	return out
}

type jobView struct {
	ID          int
	State       string
	Name        string
	LastRun     *struct{ Status, Name string } `json:"last_run"`
	Runs        []struct{ Name string }
	Effective   string   `json:"effective_schedule"`
	CommandLine []string `json:"command"`
}

// TestJobLifecycle follows a job into the cluster and out of it again.
func TestJobLifecycle(t *testing.T) {
	c, _, two := running(t)
	c.exec("UPDATE apps SET rendered_hash = 'x' WHERE id = 50")
	j := decode[jobView](t, c.want(201, c.do("POST", "/apps/50/jobs", `{"name":"hourly","schedule":"0 * * * *","command":["sh","-c","x"]}`, "Cookie", two)))
	spec := c.spec(cronPath + fmt.Sprint(j.ID))
	if spec["schedule"] != j.Effective || j.Effective == "0 * * * *" || spec["suspend"] != false || j.State != "active" {
		t.Error(j, spec["schedule"], spec["suspend"])
	}
	if hard := c.spec("/api/v1/namespaces/app-50/resourcequotas/app-quota")["hard"].(map[string]any); hard["pods"] != "3" {
		t.Error("there is no room for the job's pod:", hard)
	}
	if got := c.text("SELECT COALESCE(rendered_hash, 'again') FROM apps WHERE id = 50"); got != "again" {
		t.Error("the quota would stay as it is after the last job:", got)
	}
	if got := c.audited("app.job.create"); got != "hourly: 0 * * * *" {
		t.Error(got)
	}
	path := fmt.Sprint("/apps/50/jobs/", j.ID)
	c.want(200, c.do("PATCH", path, `{"enabled":false,"command":["true"]}`, "Cookie", two))
	if spec := c.spec(cronPath + fmt.Sprint(j.ID)); spec["suspend"] != true || !strings.Contains(fmt.Sprint(spec), "command:[true]") {
		t.Error(spec)
	}
	if got := c.audited("app.job.update"); got != "hourly: command,enabled" {
		t.Error(got)
	}
	if got := decode[jobView](t, c.do("GET", path, "", "Cookie", two)); got.State != "disabled" || !slices.Equal(got.CommandLine, []string{"true"}) {
		t.Error(got)
	}
	for i := range 12 {
		c.firing(fmt.Sprint("f-", i), "cron", j.ID, fmt.Sprintf("2026-01-01T00:%02d:00Z", i), kubetest.Object{"succeeded": 1})
	}
	c.firing("other", "cron", 1, "2026-01-02T00:00:00Z", kubetest.Object{"active": 1})
	if got := decode[jobView](t, c.do("GET", path, "", "Cookie", two)); len(got.Runs) != 10 || got.LastRun.Name != "f-11" || got.LastRun.Status != "succeeded" {
		t.Error(got)
	}
	c.want(204, c.do("DELETE", path, "", "Cookie", two))
	if c.cluster.Get(cronPath+fmt.Sprint(j.ID)) != nil || c.text("SELECT COUNT(*) FROM app_jobs WHERE name = 'hourly'") != "0" {
		t.Error("the job is still there")
	}
	c.want(404, c.do("GET", path, "", "Cookie", two))
}

// TestJobsWithoutACluster: a change is stored even when the cluster doesn't answer, and gets there with the next pass.
func TestJobsWithoutACluster(t *testing.T) {
	c, _, two := running(t)
	c.want(200, c.do("PATCH", "/apps/50/jobs/1", `{"enabled":true}`, "Cookie", two)) // so that the cluster has it
	c.services.Broken = []string{"cluster 50"}
	c.want(201, c.do("POST", "/apps/50/jobs", `{"name":"new","schedule":"0 4 * * *","command":["x"]}`, "Cookie", two))
	c.want(204, c.do("DELETE", "/apps/50/jobs/1", "", "Cookie", two))
	if jobs := decode[[]jobView](t, c.want(200, c.do("GET", "/apps/50/jobs", "", "Cookie", two))); len(jobs) != 1 || jobs[0].Name != "new" {
		t.Error("a deleted job is listed:", jobs)
	}
	c.want(404, c.do("PATCH", "/apps/50/jobs/1", `{"enabled":true}`, "Cookie", two))
	c.want(502, c.do("GET", "/apps/50/runs", "", "Cookie", two))
	c.want(502, c.do("GET", "/apps/50/runs/1", "", "Cookie", two))
	c.want(502, c.do("GET", "/apps/50/runs/1/logs", "", "Cookie", two))
	c.want(502, c.do("POST", "/apps/50/runs", `{"command":["x"]}`, "Cookie", two))

	c.services.Broken = nil
	if err := c.api.work.SyncJobs(context.Background(), 50); err != nil {
		t.Fatal(err)
	}
	if c.cluster.Get(cronPath+"1") != nil || c.cluster.Get(cronPath+"2") == nil || c.text("SELECT COUNT(*) FROM app_jobs") != "1" {
		t.Error("the cluster and the database still differ")
	}
}

// TestJobDeletedWhileApplied: a job that is deleted while another process applies it must not stay in the cluster, where
// nothing would ever stop it.
func TestJobDeletedWhileApplied(t *testing.T) {
	c, _, _ := running(t)
	once := true
	c.cluster.Fail(func(method, path string) int {
		if once && method == "PATCH" && strings.HasPrefix(path, cronPath) {
			once = false
			c.exec("DELETE FROM app_jobs WHERE id = 1")
		}
		return 0
	})
	if err := c.api.work.SyncJobs(context.Background(), 50); err != nil {
		t.Fatal(err)
	}
	if c.cluster.Get(cronPath+"1") != nil {
		t.Error("the deleted job runs forever")
	}
}

func TestJobLimits(t *testing.T) {
	c, admin, two := running(t)
	post := func(name string) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder {
			return c.do("POST", "/apps/50/jobs", `{"name":"`+name+`","schedule":"0 4 * * *","command":["x"]}`, "Cookie", two)
		}
	}
	if got := c.together(post("same"), post("same"), post("same")); got[201] != 1 || got[409] != 2 {
		t.Error("the same name:", got)
	}
	if got := c.together(post("a"), post("b"), post("c"), post("d")); got[201] != 1 || got[409] != 3 {
		t.Error("one place left:", got)
	}
	// a command has the app's secrets, so an administrator who isn't a member can't start one
	c.exec("DELETE FROM project_members WHERE user_id = 1 AND project_id = 50")
	for _, call := range [][2]string{{"GET", "/apps/50/jobs"}, {"GET", "/apps/50/jobs/1"}, {"GET", "/apps/50/jobs/1/logs"}, {"DELETE", "/apps/50/jobs/1"}, {"GET", "/apps/50/runs"},
		{"GET", "/apps/50/runs/1"}, {"GET", "/apps/50/runs/1/logs"}, {"POST", "/apps/50/sleep"}, {"POST", "/apps/50/wake"}} {
		c.want(404, c.do(call[0], call[1], "", "Cookie", admin))
	}
	c.want(404, c.do("POST", "/apps/50/runs", `{"command":["x"]}`, "Cookie", admin))
	c.want(404, c.do("POST", "/apps/50/jobs", `{"name":"a","schedule":"0 4 * * *","command":["x"]}`, "Cookie", admin))
	c.exec("UPDATE apps SET status = 'suspended', suspended_via = 'admin' WHERE id = 50")
	for _, call := range [][3]string{{"POST", "/apps/50/jobs", `{"name":"e","schedule":"0 4 * * *","command":["x"]}`}, {"PATCH", "/apps/50/jobs/1", "{}"}, {"DELETE", "/apps/50/jobs/1", ""},
		{"POST", "/apps/50/runs", `{"command":["x"]}`}, {"POST", "/apps/50/sleep", ""}, {"POST", "/apps/50/wake", ""}} {
		c.want(409, c.do(call[0], call[1], call[2], "Cookie", two))
	}
	if jobs := decode[[]jobView](t, c.want(200, c.do("GET", "/apps/50/jobs", "", "Cookie", two))); jobs[0].State != "paused" {
		t.Error(jobs[0])
	}
}

type runView struct {
	ID       int
	Status   string
	Reason   string
	ExitCode *int `json:"exit_code"`
}

// TestRuns: an app has one run at a time, and what is known about a run outlives its Job.
func TestRuns(t *testing.T) {
	c, _, two := running(t)
	start := func() *httptest.ResponseRecorder {
		return c.do("POST", "/apps/50/runs", `{"command":["sh","-c","echo not-the-`+`password=abcdef"],"timeout_seconds":60}`, "Cookie", two)
	}
	if got := c.together(start, start, start); got[201] != 1 || got[409] != 2 {
		t.Error(got)
	}
	id := c.text("SELECT MAX(id) FROM app_runs WHERE active_slot = 1")
	see := func() runView {
		return decode[runView](t, c.want(200, c.do("GET", "/apps/50/runs/"+id, "", "Cookie", two)))
	}
	if spec := c.spec(jobPath + "pp-run-" + id); spec["activeDeadlineSeconds"] != 60.0 {
		t.Error(spec["activeDeadlineSeconds"])
	}
	if got := c.audited("app.run.create"); !strings.Contains(got, "<redacted>") || strings.Contains(got, "abcdef") {
		t.Error("the audit log has the secret:", got)
	}
	if got := see(); got.Status != "pending" {
		t.Error(got)
	}
	n := 0
	_, _ = fmt.Sscan(id, &n)
	c.firing("pp-run-"+id, "run", n, "2026-01-01T00:00:00Z", kubetest.Object{"conditions": []any{kubetest.Object{"type": "Failed", "status": "True", "reason": "BackoffLimitExceeded"}}})
	c.cluster.Put("/api/v1/namespaces/app-50/pods/p", kubetest.Object{"metadata": kubetest.Object{"name": "p", "namespace": "app-50", "creationTimestamp": "2026-01-01T00:00:00Z",
		"labels": kubetest.Object{"picopaas.io/job": "run", "job-name": "pp-run-" + id}},
		"status": kubetest.Object{"containerStatuses": []any{kubetest.Object{"name": "app", "state": kubetest.Object{"terminated": kubetest.Object{"exitCode": 7}}}}}})
	c.cluster.Log("app-50", "p", "app", false, "one\nconnecting with not-the-password\nAuthorization: Bearer abcdefghijkl\n")
	if got := see(); got.Status != "failed" || got.Reason != "exit code 7" || got.ExitCode == nil || *got.ExitCode != 7 {
		t.Error(got)
	}
	logs := c.want(200, c.do("GET", "/apps/50/runs/"+id+"/logs", "", "Cookie", two)).Body.String()
	if !strings.Contains(logs, `"one"`) || strings.Contains(logs, "not-the-password") || strings.Contains(logs, "abcdefghijkl") || strings.Count(logs, "<redacted>") != 2 {
		t.Error("the app's secrets are in the log:", logs)
	}
	// K256: what can't be decrypted hides nothing else
	c.cluster.Log("app-50", "p", "app", false, "not-the-password not-the-variable\n")
	c.exec("UPDATE app_databases SET password_encrypted = 'x' WHERE app_id = 50")
	c.exec("INSERT INTO app_env_vars (app_id, `key`, value_encrypted, is_secret) VALUES (50, 'ODD', 'x', TRUE)")
	token, err := c.api.secrets.Encrypt("not-the-variable")
	if err != nil {
		t.Fatal(err)
	}
	c.exec("INSERT INTO app_env_vars (app_id, `key`, value_encrypted, is_secret) VALUES (50, 'OTHER', ?, TRUE)", token)
	if got := c.want(200, c.do("GET", "/apps/50/runs/"+id+"/logs", "", "Cookie", two)).Body.String(); !strings.Contains(got, `"<redacted> <redacted>"`) {
		t.Error("the bucket's secret and a variable are in the log:", got)
	}
	c.cluster.Remove(jobPath + "pp-run-" + id)
	c.cluster.Remove("/api/v1/namespaces/app-50/pods/p")
	if got := see(); got.Status != "failed" || got.Reason != "exit code 7" || got.ExitCode == nil {
		t.Error("forgotten with its Job:", got)
	}
	if got := c.want(200, c.do("GET", "/apps/50/runs/"+id+"/logs", "", "Cookie", two)).Body.String(); !strings.Contains(got, "The run is gone") {
		t.Error(got)
	}
	c.want(201, start()) // there is a place again
}

// TestRunsThatNeverEnd: a run is over when its time is, whatever the cluster says, and one without a Job isn't active forever.
func TestRunsThatNeverEnd(t *testing.T) {
	c, _, two := running(t)
	add := func(created string) {
		c.exec("DELETE FROM app_runs")
		c.exec("INSERT INTO app_runs (id, app_id, command, deadline_seconds, active_slot, created_at) VALUES (900, 50, '[\"x\"]', 60, 1, " + created + ")")
	}
	see := func() runView {
		return decode[[]runView](t, c.want(200, c.do("GET", "/apps/50/runs", "", "Cookie", two)))[0]
	}
	c.firing("pp-run-900", "run", 900, "2026-01-01T00:00:00Z", kubetest.Object{"active": 1, "startTime": "2026-01-01T00:00:00Z"})
	add("'2026-01-01 00:00:00'")
	if err := c.api.work.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := see(); got.Status != "failed" || got.Reason != "timed out" || c.cluster.Get(jobPath+"pp-run-900") != nil {
		t.Error(got)
	}
	add("'2026-01-01 00:00:00'")
	if got := see(); got.Status != "expired" || c.text("SELECT COUNT(*) FROM app_runs WHERE active_slot = 1") != "0" {
		t.Error(got)
	}
	c.exec("UPDATE apps SET status = 'running' WHERE id = 50")
	c.want(201, c.do("POST", "/apps/50/runs", `{"command":["x"]}`, "Cookie", two))
}

func TestRunLimits(t *testing.T) {
	c, _, two := running(t)
	run := func() *httptest.ResponseRecorder {
		return c.do("POST", "/apps/50/runs", `{"command":["x"]}`, "Cookie", two)
	}
	for app := range 3 { // others' runs fill the platform
		c.exec("INSERT INTO app_runs (app_id, command, deadline_seconds, active_slot, created_at) VALUES (?, '[\"x\"]', 60, 1, ?)", []int{20, 51, 60}[app], store.Now())
	}
	if w := c.want(429, run()); w.Header().Get("Retry-After") != "60" {
		t.Error(w.Header())
	}
	c.exec("DELETE FROM app_runs WHERE app_id != 50")
	c.exec("UPDATE apps SET status = 'deploying' WHERE id = 50")
	c.want(409, run())
	c.exec("UPDATE apps SET status = 'running' WHERE id = 50")

	// a run that can't start leaves its place to the next one
	c.cluster.Fail(func(method, path string) int {
		if method == "PATCH" && strings.HasPrefix(path, jobPath) {
			return 500
		}
		return 0
	})
	c.want(502, run())
	c.cluster.Fail(nil)
	for range 29 {
		c.exec("UPDATE app_runs SET active_slot = NULL")
		c.exec("INSERT INTO app_runs (app_id, command, deadline_seconds, created_at) VALUES (50, '[\"x\"]', 60, ?)", store.Now())
	}
	if w := c.want(429, run()); w.Header().Get("Retry-After") != "3600" {
		t.Error(w.Header())
	}
	c.exec("UPDATE app_runs SET created_at = ?", store.At(time.Now().Add(-25*time.Hour)))
	c.want(201, run())
	if got := c.text("SELECT COUNT(*) FROM app_runs"); got != "30" {
		t.Error(got, "runs are kept")
	}
}

// TestSleep: sleeping stops what runs, and waking respects the project's limit and the count of failed deploys.
func TestSleep(t *testing.T) {
	c, _, two := running(t)
	state := func() string {
		return c.text("SELECT CONCAT(status, ' ', error_count, ' ', COALESCE(status_reason, '-'), ' ', CASE WHEN slept_at IS NULL THEN 'awake' ELSE 'asleep' END) FROM apps WHERE id = 50")
	}
	c.exec("INSERT INTO app_runs (app_id, command, deadline_seconds, active_slot, created_at) VALUES (50, '[\"x\"]', 60, 1, ?)", store.Now())
	c.firing("pp-run-2", "run", 2, "2026-01-01T00:00:00Z", kubetest.Object{"active": 1})
	c.firing("done", "cron", 1, "2026-01-01T00:00:00Z", kubetest.Object{"succeeded": 1})
	c.exec("UPDATE apps SET error_count = 4, status_reason = 'x' WHERE id = 50")
	for range 2 { // the second changes nothing
		if w := c.want(200, c.do("POST", "/apps/50/sleep", "", "Cookie", two)); !strings.Contains(w.Body.String(), `"sleeping":true`) {
			t.Error(w.Body)
		}
	}
	if got := state(); got != "pending 0 - asleep" || c.text("SELECT COUNT(*) FROM audit_log WHERE action = 'app.sleep'") != "1" {
		t.Error(got)
	}
	if c.cluster.Get(jobPath+"pp-run-2") != nil || c.cluster.Get(jobPath+"done") == nil || c.text("SELECT stop_reason FROM app_runs WHERE id = 2") != "stopped: app sleeping" {
		t.Error("the app's run goes on")
	}
	if err := c.api.work.SyncJobs(context.Background(), 50); err != nil || c.spec(cronPath + "1")["suspend"] != true {
		t.Error("its job goes on", err)
	}

	c.exec("UPDATE apps SET error_count = 4 WHERE id = 50")
	c.exec("UPDATE projects SET app_limit = 0 WHERE id = 50")
	if w := c.want(409, c.do("POST", "/apps/50/wake", "", "Cookie", two)); !strings.Contains(w.Body.String(), "limit of 0 apps, so") {
		t.Error(w.Body)
	}
	c.exec("UPDATE projects SET app_limit = 1 WHERE id = 50")
	for range 2 {
		c.want(200, c.do("POST", "/apps/50/wake", "", "Cookie", two))
	}
	if got := state(); got != "pending 4 - awake" || c.text("SELECT COUNT(*) FROM audit_log WHERE action = 'app.wake'") != "1" {
		t.Error(got)
	}
	for range 5 {
		c.do("POST", "/apps/50/wake", "", "Cookie", two)
	}
	c.want(429, c.do("POST", "/apps/50/sleep", "", "Cookie", two))
}

func TestCleanLines(t *testing.T) {
	long := strings.Repeat("x", runLogBytes/2-5)
	lines, cut := cleanLines([]string{"first", long, long, "last hidden-value"}, []string{"hidden-value"}, 200)
	if len(lines) != 2 || !cut || lines[1] != "last <redacted>" {
		t.Error(len(lines), cut)
	}
	if lines, cut := cleanLines([]string{"a", "b", "c"}, nil, 2); len(lines) != 2 || lines[0] != "b" || !cut {
		t.Error(lines, cut)
	}
	if lines, cut := cleanLines(nil, nil, 2); lines == nil || len(lines) != 0 || cut {
		t.Error(lines, cut)
	}
}

// TestJobsSurviveTheCluster: whichever call fails, a pass that works brings everything to where it should be.
func TestJobsSurviveTheCluster(t *testing.T) {
	c, _, _ := running(t)
	ctx := context.Background()
	c.exec("INSERT INTO app_jobs (id, app_id, name, schedule, command, enabled, pending_delete, source, created_at) VALUES (900, 50, 'leaving', '0 3 * * *', '[\"x\"]', TRUE, TRUE, 'user', ?)", store.Now())
	c.exec("INSERT INTO app_jobs (id, app_id, name, schedule, command, enabled, pending_delete, source, created_at) VALUES (901, 50, 'odd', 'nonsense', '[\"x\"]', TRUE, FALSE, 'user', ?)", store.Now())
	for n := 1; ; n++ {
		c.exec("UPDATE apps SET sleeping = TRUE, status = 'sleeping' WHERE id = 50")
		c.exec("UPDATE app_jobs SET applied_hash = NULL WHERE id = 1")
		c.exec("DELETE FROM app_runs WHERE id > 1")
		c.exec("INSERT INTO app_runs (id, app_id, command, deadline_seconds, active_slot, created_at) VALUES (902, 50, '[\"x\"]', 60, 1, ?)", store.Now())
		c.cluster.Put(cronPath+"900", kubetest.Object{"metadata": kubetest.Object{"name": "pp-cron-900", "labels": kubetest.Object{"picopaas.io/job": "cron", "picopaas.io/job-id": "900"}}})
		c.firing("pp-run-902", "run", 902, "2026-01-01T00:00:00Z", kubetest.Object{"active": 1})
		left := n
		c.cluster.Fail(func(string, string) int {
			if left--; left == 0 {
				return 500
			}
			return 0
		})
		err := c.api.work.SyncJobs(ctx, 50)
		c.cluster.Fail(nil)
		if failed := left <= 0; failed != (err != nil) {
			t.Fatalf("call %d: %v", n, err)
		}
		if err != nil && c.text("SELECT COUNT(*) FROM app_jobs WHERE id = 900") != "1" {
			t.Fatalf("call %d: the row is gone, so nothing would delete the job", n)
		}
		if err := c.api.work.SyncJobs(ctx, 50); err != nil {
			t.Fatal(err)
		}
		if c.cluster.Get(cronPath+"900") != nil || c.cluster.Get(jobPath+"pp-run-902") != nil || c.spec(cronPath + "1")["suspend"] != true ||
			c.text("SELECT stop_reason FROM app_runs WHERE id = 902") != "stopped: app sleeping" || c.text("SELECT COUNT(*) FROM app_jobs") != "2" {
			t.Errorf("call %d: the next pass didn't repair it", n)
		}
		if err == nil {
			break
		}
		c.exec("INSERT INTO app_jobs (id, app_id, name, schedule, command, enabled, pending_delete, source, created_at) VALUES (900, 50, 'leaving', '0 3 * * *', '[\"x\"]', TRUE, TRUE, 'user', ?)", store.Now())
	}
}

// TestRunStarts: a run that the cluster didn't take is over at once, and an app that was stopped meanwhile gets none.
func TestRunStarts(t *testing.T) {
	c, _, two := running(t)
	run := func() *httptest.ResponseRecorder {
		return c.do("POST", "/apps/50/runs", `{"command":["x"]}`, "Cookie", two)
	}
	for _, kind := range []string{"resourcequotas", "jobs"} {
		c.cluster.Fail(func(method, path string) int {
			if method == "PATCH" && strings.Contains(path, "/"+kind+"/") {
				return 500
			}
			return 0
		})
		c.want(502, run())
		if got := c.text("SELECT COUNT(*) FROM app_runs WHERE active_slot = 1"); got != "0" {
			t.Errorf("%s: a run that never started is in the way", kind)
		}
	}
	c.cluster.Calls()
	c.cluster.Fail(func(_, path string) int {
		if strings.Contains(path, "/resourcequotas/") { // someone puts it to sleep while there is made room for the run
			c.exec("UPDATE apps SET sleeping = TRUE WHERE id = 50")
		}
		return 0
	})
	c.want(502, run())
	if got := c.cluster.Calls(); slices.ContainsFunc(got, func(call string) bool { return strings.HasPrefix(call, "PATCH "+jobPath) }) {
		t.Error("a sleeping app got a run:", got)
	}
}
