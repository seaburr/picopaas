package reconciler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/store"
)

type obj = kubetest.Object

// measure puts pods of app 1 in the cluster that use this much CPU; one without metrics uses "".
func (p *platform) measure(cpu ...string) {
	p.kube.Put("/api/v1/nodes/n", obj{"metadata": obj{"name": "n"}})
	p.kube.Put("/apis/metrics.k8s.io/v1beta1/nodes/n", obj{"metadata": obj{"name": "n"}, "usage": obj{"cpu": "1", "memory": "1Gi"}})
	for i, c := range cpu {
		name := string(rune('a' + i))
		p.kube.Put("/api/v1/namespaces/app-1/pods/"+name, obj{"metadata": obj{"name": name, "namespace": "app-1"}, "status": obj{"phase": "Running"}})
		if c != "" {
			p.kube.Put("/apis/metrics.k8s.io/v1beta1/namespaces/app-1/pods/"+name, obj{"metadata": obj{"name": name, "namespace": "app-1"},
				"containers": []any{obj{"usage": obj{"cpu": c, "memory": "64Mi"}}}})
		}
	}
}

func TestSample(t *testing.T) {
	t.Parallel()
	p := setup(t)
	for id, status := range []string{1: "running", 2: "suspended", 3: "running"} {
		if status != "" {
			p.app(id, status, nil)
		}
	}
	sample := func() {
		t.Helper()
		p.health.look = nil
		if err := p.Sample(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	p.kube.Put("/api/v1/nodes/n", obj{"metadata": obj{"name": "n"}})
	sample() // a cluster without metrics
	p.is("SELECT COUNT(*) FROM app_metric_samples", "0")
	p.measure("100m", "50m", "")
	sample()
	p.is("SELECT CONCAT(app_id, ' ', cpu_m, ' ', mem_mi, ' ', pods, ' ', per_pod) FROM app_metric_samples", `1 150 128 3 {"a": [100, 64], "b": [50, 64]}`)
	p.kube.Fail(func(string, string) int { return 500 })
	sample()
	p.is("SELECT COUNT(*) FROM app_metric_samples", "1")
}

// TestLook: the cluster is asked once in a while, not for every question, and a failure is remembered too.
func TestLook(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.measure("1m")
	asked := 0
	p.kube.Fail(func(_, path string) int {
		if path == "/api/v1/nodes" {
			asked++
		}
		return 0
	})
	for range 3 {
		if l := p.Cluster(t.Context()); l.Failed != "" || len(l.Nodes) != 1 || len(l.Pods) != 1 {
			t.Fatalf("%+v", l)
		}
	}
	p.health.look.At = time.Now().Add(-healthKept)
	p.kube.Fail(func(string, string) int { asked++; return 503 })
	for range 2 {
		if l := p.Cluster(t.Context()); l.Failed != "cluster snapshot failed (HTTP 503)" || l.Snapshot == nil {
			t.Errorf("%+v", l)
		}
	}
	if asked != 2 {
		t.Error("asked", asked, "times")
	}
	// where the background work runs, nobody waits
	p.cfg.Work.Reconciler, p.health.look = true, nil
	if l := p.Cluster(t.Context()); l != nil || asked != 2 {
		t.Error("waited for the cluster")
	}
}

type sick struct {
	dbadmin.Admin
	err   error
	asked *int
}

func (s sick) Health(context.Context) (*dbadmin.Health, error) {
	*s.asked++
	return &dbadmin.Health{}, s.err
}

func TestServerHealth(t *testing.T) {
	t.Parallel()
	p := setup(t)
	asked, broken := 0, error(nil)
	p.Databases = func(dbadmin.Server) dbadmin.Admin { return sick{err: broken, asked: &asked} }
	s := &store.DBServer{ID: 1, Token: p.token("not-the-password")}
	for range 2 {
		if h := p.Server(t.Context(), s); h.Failed != "" || h.Health == nil {
			t.Errorf("%+v", h)
		}
	}
	for _, c := range []struct {
		err  error
		want string
	}{{errRefused, "unreachable or query failed"}, {&mysql.MySQLError{Number: 1045, Message: "db.example.com"}, "server_health failed (mysql error 1045)"}} {
		broken = c.err
		p.ForgetServer(1)
		if h := p.Server(t.Context(), s); h.Failed != c.want || h.Health != nil {
			t.Errorf("%+v", h)
		}
	}
	if asked != 3 {
		t.Error("asked", asked, "times")
	}
	p.ForgetServer(1)
	s.Token = "broken"
	if h := p.Server(t.Context(), s); h.Failed != "unreachable or query failed" || asked != 3 {
		t.Errorf("%+v", h)
	}
}

func TestTraffic(t *testing.T) {
	t.Parallel()
	p := setup(t, "ABUSE_TRAFFIC_ENABLED", "1")
	p.app(1, "running", map[string]string{"image": "'a/tor'"})
	p.app(2, "sleeping", nil)
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"pods":[{"podRef":{"namespace":"app-1"},"network":{"rxBytes":5,"txBytes":6}},{"podRef":{"namespace":"app-2"},"network":{"rxBytes":1}}]}`))
	}))
	defer node.Close()
	host, port, _ := strings.Cut(strings.TrimPrefix(node.URL, "https://"), ":")
	var n int
	if err := json.Unmarshal([]byte(port), &n); err != nil {
		t.Fatal(err)
	}
	p.kubelets = kube.Kubelets{Port: n, HTTP: node.Client()}
	p.exec("INSERT INTO app_traffic_samples (app_id, ts, rx_bytes, tx_bytes) VALUES (1, '2026-01-01 00:00:00', 1, 1)")

	// without a node to ask there are no numbers, but the rules are checked all the same
	p.kube.Put("/api/v1/nodes/n", obj{"metadata": obj{"name": "n"}})
	if err := p.Alerts(t.Context()); err == nil || !strings.Contains(err.Error(), "measuring traffic") {
		t.Error(err)
	}
	p.is("SELECT COUNT(*) FROM security_alerts", "1")
	p.kube.Put("/api/v1/nodes/n", obj{"metadata": obj{"name": "n"}, "status": obj{"addresses": []any{obj{"type": "InternalIP", "address": host}}}})
	if err := p.Alerts(t.Context()); err != nil {
		t.Error(err)
	}
	p.is("SELECT CONCAT(COUNT(*), ' ', MIN(app_id), ' ', MAX(rx_bytes), ' ', MAX(tx_bytes)) FROM app_traffic_samples", "1 1 5 6")
}

// TestFlowRelay: the flows are followed only where that is configured, and stopping ends it.
func TestFlowRelay(t *testing.T) {
	t.Parallel()
	if s := setup(t).FlowStatus(); s.On || s.Running || s.Up {
		t.Errorf("%+v", s)
	}
	p := setup(t, "ABUSE_FLOWS_ENABLED", "1", "ABUSE_FLOWS_RELAY_ADDR", "127.0.0.1:1", "RECONCILER_ENABLED", "1")
	ctx, stop := context.WithCancel(t.Context())
	wait := p.Start(ctx)
	if s := p.FlowStatus(); !s.On || !s.Running || s.Up {
		t.Errorf("%+v", s)
	}
	if err := p.checkFlows(ctx); err != nil {
		t.Error(err)
	}
	stop()
	wait()
}
