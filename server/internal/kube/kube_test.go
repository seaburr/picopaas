package kube

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
)

var ctx = context.Background()

func unix(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	if time.Since(t).Abs() < time.Hour {
		return "now"
	}
	return t.Unix()
}

func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func list2(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Every answer about a random cluster is the one Python's client gives.
func TestSameAsPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/clusters.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Objects map[string]kubetest.Object
		Logs    map[string]string
		Want    map[string]any
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 50 {
		t.Fatalf("only %d clusters", len(cases))
	}
	for i, k := range cases {
		s := kubetest.New(t)
		for p, o := range k.Objects {
			s.Put(p, o)
		}
		for at, text := range k.Logs {
			p := strings.Split(at, "/")
			s.Log(p[0], p[1], p[2], p[3] == "true", text)
		}
		c, ns := New(s.URL), "app-1"
		check := func(what string, got any, err error) {
			t.Helper()
			if errors.Is(err, ErrUnknown) {
				got = "unknown"
			} else if err != nil {
				t.Fatalf("cluster %d, %s: %v", i, what, err)
			}
			b, _ := json.Marshal(got)
			var g any
			_ = json.Unmarshal(b, &g)
			if !reflect.DeepEqual(g, k.Want[what]) {
				w, _ := json.Marshal(k.Want[what])
				t.Errorf("cluster %d, %s:\n go     %.1500s\n python %.1500s", i, what, b, w)
			}
		}
		infos := func(l []PodInfo) []any {
			out := []any{}
			for _, p := range l {
				out = append(out, []any{p.Name, p.Phase, orNil(p.Rollout), unix(p.Created), unix(p.Started), p.Ready, p.Current, p.Terminating})
			}
			return out
		}
		logs := func(l *Logs) any {
			if l == nil {
				return nil
			}
			names, sections := []string{}, []any{}
			for _, p := range l.Pods {
				names = append(names, p.Name)
			}
			for _, x := range l.Sections {
				sections = append(sections, []any{x.Pod, list2(x.Lines), orNil(x.Note), x.Restarts})
			}
			return map[string]any{"pod": orNil(l.Pod), "lines": list2(l.Lines), "note": orNil(l.Note), "pods": names, "sections": sections}
		}

		status, err := c.Status(ctx, ns)
		check("status", status, err)
		u, err := c.UsedLimits(ctx, ns)
		var used any
		if u.Pods > 0 {
			used = map[string]int64{"cpu_limit_m": u.CPUM, "mem_limit_mi": u.MemMi, "ephemeral_limit_mi": u.EphemeralMi, "pods": u.Pods}
		}
		check("used", used, err)
		hint, err := c.PendingHint(ctx, ns)
		check("hint", hint, err)
		all, err := c.Restarts(ctx)
		restarts := map[string][]any{}
		for n, l := range all {
			for _, e := range l {
				restarts[n] = append(restarts[n], []any{e.Key, e.Kind, unix(e.At), e.ExitCode})
			}
		}
		check("restarts", restarts, err)
		p, err := c.PodInfos(ctx, ns)
		check("infos", infos(p), err)
		l, err := c.PodLogs(ctx, ns, 60, "")
		check("logs", logs(l), err)
		l, err = c.PodLogs(ctx, ns, 60, "p1")
		check("log", logs(l), err)
		ev, err := c.PodEvents(ctx, ns, "p0")
		events := []any{}
		for _, e := range ev {
			events = append(events, map[string]any{"at": unix(e.At), "type": e.Type, "reason": e.Reason, "count": e.Count, "message": e.Message})
		}
		check("events", events, err)
		cr, err := c.CronJobs(ctx, ns)
		cron := []any{}
		for _, j := range cr {
			cron = append(cron, map[string]any{"name": j.Name, "ref_id": j.Ref, "suspend": j.Suspend})
		}
		check("cron", cron, err)
		js, err := c.Jobs(ctx, ns)
		jobs := []any{}
		for _, j := range js {
			m := map[string]any{"name": j.Name, "kind": j.Kind, "ref_id": j.Ref, "created_at": unix(j.Created), "started_at": unix(j.Started), "finished_at": unix(j.Finished), "phase": j.Phase, "reason": orNil(j.Reason)}
			if j.Ref == 0 {
				m["ref_id"] = nil
			}
			if j.ExitCode != nil {
				m["exit_code"] = *j.ExitCode
			}
			jobs = append(jobs, m)
		}
		check("jobs", jobs, err)
		jl, err := c.JobLogs(ctx, ns, "j1", 60)
		check("job log", jl, err)
		pp, err := c.PlatformPods(ctx)
		platform := []any{}
		for _, p := range pp {
			platform = append(platform, map[string]any{"namespace": p.Namespace, "name": p.Name, "phase": p.Phase, "ready": p.Ready, "restarts": p.Restarts, "containers": p.Containers})
		}
		check("platform", platform, err)
		v, err := c.VolumePhase(ctx, ns, "v")
		check("volume", orNil(v), err)
		snap, err := c.Snapshot(ctx)
		b, _ := json.Marshal(snap)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		m["errors"] = len(snap.Errors)
		check("snapshot", m, err)
		spaces, err := c.AppNamespaces(ctx)
		names := []string{}
		for n := range spaces {
			names = append(names, n)
		}
		check("namespaces", names, err)
		s.Calls()
		n, err := c.DeleteFinishedPods(ctx, time.Hour)
		check("finished", n, err)
		deleted := []string{}
		for _, call := range s.Calls() {
			at := strings.Split(call, "/")
			deleted = append(deleted, at[4]+"/"+at[6])
		}
		slices.Sort(deleted)
		check("deleted", deleted, nil)
	}
}

func TestQuantity(t *testing.T) {
	for q, want := range map[quantity][2]int64{"": {}, "x": {}, "2.5m": {2, 0}, "3.5m": {4, 0}, "2500001n": {3, 0}, "1": {1000, 0}, "1536Ki": {1572864000, 1}, "1Gi": {1073741824000, 1024}, "-1": {-1000, -1}} {
		if got := [2]int64{q.milli(), q.mi()}; got != want {
			t.Errorf("%q = %v, want %v", q, got, want)
		}
	}
}

func TestApplyAndDelete(t *testing.T) {
	s := kubetest.New(t)
	c := New(s.URL + "/")
	o := func(kind, ns, name string) any {
		return map[string]any{"kind": kind, "metadata": map[string]any{"name": name, "namespace": ns}}
	}
	if err := c.Apply(ctx, []any{o("Namespace", "app-1", "app-1"), o("Ingress", "app-1", "a/../b")}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app-1", "app-1"} { // the second time it is already gone
		if err := c.DeleteNamespace(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Delete(ctx, "Secret", "app-1", ""); err == nil {
		t.Error("deleted every secret")
	}
	want := []string{"PATCH /api/v1/namespaces/app-1", "PATCH /apis/networking.k8s.io/v1/namespaces/app-1/ingresses/a/../b", "DELETE /api/v1/namespaces/app-1", "DELETE /api/v1/namespaces/app-1"}
	if got := s.Calls(); !slices.Equal(got, want) {
		t.Errorf("calls %q", got)
	}
}

// A refusal reaches the log with the API's words and without what we sent.
func TestErrors(t *testing.T) {
	s := kubetest.New(t)
	c := New(s.URL)
	s.Fail(func(string, string) int { return http.StatusForbidden })
	secret := map[string]any{"kind": "Secret", "metadata": map[string]any{"name": "x", "namespace": "app-1"}, "stringData": map[string]any{"A": "not-the-password"}}
	err := c.Apply(ctx, []any{secret})
	if err == nil || strings.Contains(err.Error(), "not-the-password") || !strings.Contains(err.Error(), "403 Refused: refused by the test") {
		t.Errorf("error %v", err)
	}
	for name, f := range map[string]func() error{
		"delete": func() error { return c.Delete(ctx, "Job", "app-1", "x") }, "status": func() error { _, err := c.Status(ctx, "app-1"); return err },
		"used": func() error { _, err := c.UsedLimits(ctx, "app-1"); return err }, "hint": func() error { _, err := c.PendingHint(ctx, "app-1"); return err },
		"restarts": func() error { _, err := c.Restarts(ctx); return err }, "finished": func() error { _, err := c.DeleteFinishedPods(ctx, 0); return err },
		"infos": func() error { _, err := c.PodInfos(ctx, "app-1"); return err }, "logs": func() error { _, err := c.PodLogs(ctx, "app-1", 1, "x"); return err },
		"events": func() error { _, err := c.PodEvents(ctx, "app-1", "x"); return err }, "cron": func() error { _, err := c.CronJobs(ctx, "app-1"); return err },
		"jobs": func() error { _, err := c.Jobs(ctx, "app-1"); return err }, "job log": func() error { _, err := c.JobLogs(ctx, "app-1", "x", 1); return err },
		"platform": func() error { _, err := c.PlatformLog(ctx, "traefik", "x", "y", LogOptions{}); return err }, "volume": func() error { _, err := c.VolumePhase(ctx, "app-1", "x"); return err },
		"snapshot": func() error { _, err := c.Snapshot(ctx); return err }, "namespaces": func() error { _, err := c.AppNamespaces(ctx); return err },
		"network": func() error { _, err := c.NetworkTotals(ctx, Kubelets{}); return err },
	} {
		if err := f(); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
			t.Errorf("%s: error %v", name, err)
		}
	}
}

// Callers name an app's namespace by its id. Anything else is refused before the API is asked.
func TestNamespaces(t *testing.T) {
	s := kubetest.New(t)
	c := New(s.URL)
	s.Fail(func(m, p string) int { t.Errorf("asked for %s %s", m, p); return 500 })
	for name, f := range map[string]func(ns string) error{
		"infos": func(ns string) error { _, err := c.PodInfos(ctx, ns); return err }, "logs": func(ns string) error { _, err := c.PodLogs(ctx, ns, 1, ""); return err },
		"events": func(ns string) error { _, err := c.PodEvents(ctx, ns, "x"); return err }, "cron": func(ns string) error { _, err := c.CronJobs(ctx, ns); return err },
		"jobs": func(ns string) error { _, err := c.Jobs(ctx, ns); return err }, "job log": func(ns string) error { _, err := c.JobLogs(ctx, ns, "x", 1); return err },
	} {
		if err := f("picopaas-system"); !errors.Is(err, errOutside) {
			t.Errorf("%s: error %v", name, err)
		}
	}
	for _, ns := range []string{"app-1", "kube-system", "default", "", "a/b", "A", "x\n"} {
		if _, err := c.PlatformLog(ctx, ns, "x", "y", LogOptions{}); !errors.Is(err, errOutside) {
			t.Errorf("read the platform log of %q: %v", ns, err)
		}
	}
}

func TestPlatformLog(t *testing.T) {
	s := kubetest.New(t)
	s.Put("/api/v1/namespaces/traefik/pods/t", kubetest.Object{"metadata": kubetest.Object{"name": "t", "namespace": "traefik"}, "spec": kubetest.Object{"containers": []any{kubetest.Object{"name": "main"}}}})
	s.Log("traefik", "t", "main", true, "a\nb\n")
	c := New(s.URL)
	got, err := c.PlatformLog(ctx, "traefik", "t", "main", LogOptions{Tail: 5, Since: 60, Previous: true})
	if err != nil || !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("log %q, %v", got, err)
	}
	if _, err := c.PlatformLog(ctx, "traefik", "t", "other", LogOptions{Tail: 5}); !errors.Is(err, ErrUnknown) {
		t.Errorf("unknown container: %v", err)
	}
}

// The list of pods is reused for a moment, but a pod that isn't on it is looked up.
func TestListedPods(t *testing.T) {
	s := kubetest.New(t)
	lists := 0
	s.Fail(func(m, p string) int {
		if strings.HasSuffix(p, "/pods") {
			lists++
		}
		return 0
	})
	put := func(name string) {
		s.Put("/api/v1/namespaces/app-1/pods/"+name, kubetest.Object{"metadata": kubetest.Object{"name": name, "namespace": "app-1"}, "status": kubetest.Object{"phase": "Running"}})
		s.Log("app-1", name, "app", false, name+"\n")
	}
	c := New(s.URL)
	put("a")
	for range 3 {
		if _, err := c.PodInfos(ctx, "app-1"); err != nil {
			t.Fatal(err)
		}
	}
	if lists != 1 {
		t.Errorf("listed the pods %d times", lists)
	}
	put("b")
	if l, err := c.PodLogs(ctx, "app-1", 5, "b"); err != nil || !slices.Equal(l.Lines, []string{"b"}) {
		t.Errorf("new pod: %v, %v", l, err)
	}
	for i := range listsMax + 5 {
		if _, err := c.appPods(ctx, "app-1"+strings.Repeat("0", i)); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.listed) > listsMax {
		t.Errorf("keeps %d lists", len(c.listed))
	}
}

func TestInCluster(t *testing.T) {
	var auth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "https://"), ":")
	env := map[string]string{"KUBERNETES_SERVICE_HOST": host, "KUBERNETES_SERVICE_PORT": port}
	getenv := func(k string) string { return env[k] }
	dir := t.TempDir() + "/"
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := inCluster(getenv, dir); err == nil {
		t.Error("worked without a CA")
	}
	write("ca.crt", "nothing")
	if _, err := inCluster(getenv, dir); err == nil {
		t.Error("worked with a broken CA")
	}
	write("ca.crt", pemOf(srv.Certificate().Raw))
	c, err := inCluster(getenv, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AppNamespaces(ctx); err == nil {
		t.Error("worked without a token")
	}
	for _, token := range []string{"one", "two"} { // it is replaced while we run
		write("token", token+"\n")
		if _, err := c.AppNamespaces(ctx); err != nil || auth != "Bearer "+token {
			t.Errorf("signed in with %q: %v", auth, err)
		}
	}
	if _, err := InCluster(func(string) string { return "" }); err == nil {
		t.Error("worked outside a cluster")
	}
}

func TestNetworkTotals(t *testing.T) {
	status := http.StatusOK
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"pods":[{"podRef":{"namespace":"app-1"},"network":{"rxBytes":1,"txBytes":2,"interfaces":[{"rxBytes":10,"txBytes":20},{"rxBytes":1}]}},
			{"podRef":{"namespace":"app-1"},"network":{"rxBytes":100,"txBytes":200}},{"podRef":{"namespace":"traefik"},"network":{"rxBytes":5}},{"podRef":{"namespace":"app-2"}}]}`))
	}))
	defer node.Close()
	host, port, _ := strings.Cut(strings.TrimPrefix(node.URL, "https://"), ":")
	var n int
	_ = json.Unmarshal([]byte(port), &n)
	s := kubetest.New(t)
	at := func(kind string) {
		s.Put("/api/v1/nodes/n", kubetest.Object{"metadata": kubetest.Object{"name": "n"}, "status": kubetest.Object{"addresses": []any{kubetest.Object{"type": kind, "address": host}}}})
	}
	c, k := New(s.URL), Kubelets{n, node.Client()}
	for _, kind := range []string{"InternalIP", "ExternalIP"} {
		at(kind)
		got, err := c.NetworkTotals(ctx, k)
		if want := map[string]Traffic{"app-1": {111, 220}, "app-2": {}}; err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, %v", kind, got, err)
		}
	}
	status = http.StatusForbidden
	if got, err := c.NetworkTotals(ctx, k); err == nil {
		t.Errorf("a node refused, and the total is %v", got)
	}
	at("Hostname")
	if _, err := c.NetworkTotals(ctx, k); err == nil {
		t.Error("a node without an address was left out")
	}
}

func pemOf(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
