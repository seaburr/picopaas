package alerts

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// What the rules say about many random histories is compared with Python's by server/parity/alerts.py.

func TestTool(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/tools.json")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	if err := json.Unmarshal(raw, &names); err != nil || len(names) < 100 {
		t.Fatal(len(names), err)
	}
	for image, want := range names {
		if got := Tool(image); got != want {
			t.Errorf("%q is %q, want %q", image, got, want)
		}
	}
}

type world struct {
	*Watch
	t   *testing.T
	now store.Time
}

func fresh(t *testing.T) *world {
	vars := map[string]string{"ENVIRONMENT": "dev", "DATABASE_URL": storetest.New(t)}
	cfg, err := config.Load(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	w := &world{watch(db, cfg), t, store.At(time.Date(2026, 12, 20, 12, 30, 0, 0, time.UTC))}
	for i := 1; i <= 3; i++ {
		w.exec("INSERT INTO users (id, email, password_hash, role, app_limit, created_at) VALUES (%d, 'u%d@example.com', 'x', 'user', 5, '2026-01-01 00:00:00')", i, i)
	}
	w.exec("INSERT INTO projects (id, name, slug, is_personal, created_by, created_at) VALUES (1, 'p', 'p', FALSE, 1, '2026-01-01 00:00:00')")
	w.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (1, 1, 'owner', '2026-01-01 00:00:00')")
	w.app(1, "example/app:1", "NULL")
	return w
}

func (w *world) exec(q string, args ...any) {
	w.t.Helper()
	if _, err := w.DB.RawForTests().Exec(fmt.Sprintf(q, args...)); err != nil {
		w.t.Fatalf("%v in %s", err, q)
	}
}

func (w *world) app(id int, image, deleted string) {
	w.t.Helper()
	w.exec("INSERT INTO apps (id, owner_id, project_id, name, hostname, image, port, want_db, want_storage, status, created_at, deleted_at) VALUES (%d, 1, 1, 'a', 'h%d', '%s', 80, FALSE, FALSE, 'running', '2026-01-01 00:00:00', %s)",
		id, id, image, deleted)
}

// ago is a time in quotes, some seconds before now.
func (w *world) ago(seconds int) string {
	return w.now.Add(-time.Duration(seconds) * time.Second).Format("'2006-01-02 15:04:05'")
}

// done writes n lines into the audit log, a second apart. by is the actor's id, or a name.
func (w *world) done(n int, action, by, target string) {
	w.t.Helper()
	id, name := by, "NULL"
	if by != "NULL" && by[0] > '9' {
		id, name = "NULL", "'"+by+"'"
	}
	for i := range n {
		w.exec("INSERT INTO audit_log (at, actor_id, actor_email, action, target_id) VALUES (%s, %s, %s, '%s', %s)", w.ago(100+i), id, name, action, target)
	}
}

func (w *world) kinds() (out []string) {
	w.t.Helper()
	all, err := store.Alerts(w.t.Context(), w.DB, "acknowledged_at IS NULL ORDER BY kind, id")
	if err != nil {
		w.t.Fatal(err)
	}
	for _, a := range all {
		out = append(out, a.Kind)
	}
	return out
}

func (w *world) run(want int) {
	w.t.Helper()
	if n, err := w.Run(w.t.Context(), w.now); n != want || err != nil {
		w.t.Errorf("%d alerts changed, want %d: %v", n, want, err)
	}
}

// TestRules: each history is one step short of an alert, and more is the step.
func TestRules(t *testing.T) {
	t.Parallel()
	spend := func(w *world, user, seconds, n int) {
		for i := range n {
			w.exec("INSERT INTO kaisen_events (project_id, user_id, model, input_tokens, cache_write_tokens, cache_read_tokens, output_tokens, usd, at) VALUES (1, %d, 'm', 1, 0, 0, 1, 0.5, %s)", user, w.ago(seconds+i))
		}
	}
	used := func(w *world, from, to, cpu int) {
		for i := from; i < to; i++ {
			w.exec("INSERT INTO app_metric_samples (app_id, ts, cpu_m, mem_mi, pods, per_pod) VALUES (1, %s, %d, 5, 1, NULL)", w.ago(60*i), cpu)
		}
	}
	moved := func(w *world, seconds int, rx, tx int64) {
		w.exec("INSERT INTO app_traffic_samples (app_id, ts, rx_bytes, tx_bytes) VALUES (1, %s, %d, %d)", w.ago(seconds), rx, tx)
	}
	for name, c := range map[string]struct {
		almost, more func(w *world)
		kinds        []string
	}{
		"admin": {func(w *world) { w.done(9, "user.approve", "1", "NULL") }, func(w *world) { w.done(1, "settings.update", "1", "NULL") }, []string{"admin_burst"}},
		"break-glass key": {func(w *world) {
			w.done(9, "user.suspend", "manage-cli", "NULL")
			w.done(3, "user.promote", "someone", "'2'")
		},
			func(w *world) { w.done(1, "user.promote", "root-management-key", "'2'") }, []string{"privilege_outside_web"}},
		"root key": {func(*world) {}, func(w *world) { w.done(1, "root.auth_failed", "NULL", "NULL") }, []string{"root_auth_failed"}},
		"new key": {func(w *world) { w.done(29, "app.update", "2", "NULL"); w.done(1, "apikey.create", "3", "'7'") }, func(w *world) {
			w.exec("INSERT INTO audit_log (at, actor_id, action, target_id) VALUES (%s, 2, 'apikey.create', '8')", w.ago(200))
			w.done(1, "app.update", "2", "NULL")
		}, []string{"new_key_burst"}},
		"new key that was throttled": {func(w *world) {
			w.exec("INSERT INTO audit_log (at, actor_id, action, target_id) VALUES (%s, 2, 'apikey.create', '8')", w.ago(200))
		},
			func(w *world) { w.done(1, "api_key.rate_limited", "NULL", "'2'") }, []string{"new_key_burst"}},
		"logins": {func(w *world) { w.done(49, "login.failed", "a@example.com", "NULL") }, func(w *world) { w.done(1, "login.failed", "b@example.com", "NULL") }, []string{"login_pressure"}},
		"lockouts": {func(w *world) {
			for _, who := range []string{"a", "b", "c", "d"} {
				w.done(10, "login.failed", who+"@example.com", "NULL")
			}
			w.done(9, "login.failed", "e@example.com", "NULL")
		}, func(w *world) { w.done(1, "login.failed", "E@example.com", "NULL") }, []string{"login_lockouts", "login_pressure"}},
		"made-up keys": {func(w *world) {
			key := map[store.Dialect]string{store.Postgres: `"key", window_start, "count"`}[w.DB.Dialect]
			if key == "" {
				key = "`key`, window_start, `count`"
			}
			w.exec("INSERT INTO auth_throttle ("+key+") VALUES ('invalid-api-key:global:1', %s, 99), ('invalid-api-key:10.0.0.1', %s, 500)", w.ago(300), w.ago(300))
		}, func(w *world) {
			w.exec("UPDATE auth_throttle SET %s = 100 WHERE window_start < %s", quoted(w, "count"), w.ago(0))
		}, []string{"invalid_api_keys"}},
		"accounts": {func(w *world) {
			w.done(9, "user.approve", "1", "NULL")
			w.done(9, "user.delete", "2", "NULL")
			w.done(1, "user.reject", "3", "NULL")
		}, func(w *world) { w.done(1, "user.reject", "3", "NULL") }, []string{"mass_account_changes"}},
		"a spike":    {func(w *world) { spend(w, 1, 60, 3) }, func(w *world) { spend(w, 1, 60, 1) }, []string{"kaisen_spend_spike"}},
		"an hour":    {func(w *world) { spend(w, 1, 60, 9); spend(w, 1, 86400, 100) }, func(w *world) { spend(w, 1, 60, 1) }, []string{"kaisen_hour_spend"}},
		"a member":   {func(w *world) { spend(w, 1, 60, 9); spend(w, 1, 86400, 100) }, func(w *world) { spend(w, 2, 60, 10) }, []string{"kaisen_hour_spend", "kaisen_member_spend"}},
		"an image":   {func(w *world) { w.app(2, "a/tor", "'2026-02-01 00:00:00'") }, func(w *world) { w.app(3, "a/tor", "NULL") }, []string{"image_denylist"}},
		"at a limit": {func(w *world) { used(w, 0, 161, w.limit()) }, func(w *world) { used(w, 161, 179, w.limit()) }, []string{"cpu_pinned"}},
		"a proxy":    {func(w *world) { moved(w, 900, 5<<30, 5<<30); moved(w, 600, 0, 0) }, func(w *world) { moved(w, 300, 1<<28, 2<<30) }, []string{"proxy_traffic"}},
		"much":       {func(w *world) { moved(w, 900, 0, 0); moved(w, 600, 5<<30, 4<<30) }, func(w *world) { moved(w, 300, 5<<30, 5<<30) }, []string{"high_throughput"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := fresh(t)
			c.almost(w)
			w.run(0)
			c.more(w)
			w.run(len(c.kinds))
			if got := w.kinds(); !slices.Equal(got, c.kinds) {
				t.Errorf("%q, want %q", got, c.kinds)
			}
			w.run(0) // nothing new
		})
	}
}

func quoted(w *world, column string) string {
	if w.DB.Dialect == store.Postgres {
		return `"` + column + `"`
	}
	return "`" + column + "`"
}

func (w *world) limit() int { return int(w.Config.CPULimitM) }

// TestBrokenRule: one that fails doesn't keep the others from looking.
func TestBrokenRule(t *testing.T) {
	t.Parallel()
	w := fresh(t)
	w.app(3, "a/tor", "NULL")
	w.exec("DROP TABLE audit_log")
	n, err := w.Run(t.Context(), w.now)
	if n != 1 || err == nil || !strings.Contains(err.Error(), `the rule "admin burst"`) {
		t.Error(n, err)
	}
	w.exec("DROP TABLE security_alerts")
	if _, err := w.Run(t.Context(), w.now); err == nil {
		t.Error("nothing was stored, and nothing was said")
	}
}

func TestBetween(t *testing.T) {
	at := func(rx, tx int64) *store.Traffic { return &store.Traffic{RX: rx, TX: tx} }
	got := Between([]*store.Traffic{at(1, 1), at(5, 2), at(0, 9), at(3, 9)}) // a new pod in between
	if want := []Moved{{RX: 4, TX: 1}, {RX: 3}}; !slices.Equal(got, want) {
		t.Error(got)
	}
	if got := Between(nil); got == nil || len(got) > 0 {
		t.Error(got)
	}
}

func TestFlows(t *testing.T) {
	t.Parallel()
	w := fresh(t)
	w.app(2, "x", "'2026-02-01 00:00:00'")
	add := func(f *Flows, app int64, n, hosts, ports int, from int, refused bool) {
		for i := range n {
			f.Add(Flow{App: app, Host: fmt.Sprint("198.51.100.", i%hosts), Port: from + i%ports, Dropped: refused, At: w.now.Add(-time.Minute)})
		}
	}
	for _, c := range []struct {
		app                   int64
		n, hosts, ports, from int
		refused               bool
		kinds                 []string
	}{
		{1, 199, 199, 1, 443, false, nil}, {1, 200, 200, 1, 443, false, []string{"outbound_host_scan"}}, {1, 99, 10, 99, 100, false, nil}, {1, 110, 10, 110, 1024, false, []string{"outbound_port_scan"}},
		{1, 110, 11, 110, 1024, false, nil}, {1, 49, 49, 1, 22, false, nil}, {1, 50, 50, 1, 22, false, []string{"outbound_brute_force"}}, {1, 99, 9, 2, 25, true, nil},
		{1, 100, 9, 2, 25, true, []string{"outbound_blocked_ports"}}, {2, 300, 300, 1, 443, false, nil}, // a deleted app
	} {
		w.exec("DELETE FROM security_alerts")
		f := NewFlows()
		add(f, c.app, c.n, c.hosts, c.ports, c.from, c.refused)
		n, err := w.CheckFlows(t.Context(), f, w.now)
		if got := w.kinds(); n != len(c.kinds) || err != nil || !slices.Equal(got, c.kinds) {
			t.Errorf("%+v: %d %q %v", c, n, got, err)
		}
		if s := f.Seen(); s.Flows != c.n || s.Apps != 1 || !s.Last.Valid {
			t.Errorf("%+v", s)
		}
	}
	f := NewFlows()
	add(f, 1, 300, 300, 1, 443, false)
	if n, err := w.CheckFlows(t.Context(), f, store.At(w.now.Add(time.Hour))); n != 0 || err != nil || f.Seen().Apps != 0 {
		t.Error("old flows count, or stay:", n, err)
	}
	add(f, 1, 300, 300, 1, 443, false)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if _, err := w.CheckFlows(ctx, f, w.now); err == nil {
		t.Error("nobody knows which apps are deleted, and nothing was said")
	}
}

// TestFlowsAreBounded: no app, and no number of apps, makes this grow without end. A full set makes room for new things.
func TestFlowsAreBounded(t *testing.T) {
	f, now := NewFlows(), time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for i := range 50000 {
		f.Add(Flow{App: 1, Host: fmt.Sprint(i), Port: i % 65536, At: now})
		f.Add(Flow{App: 1, Host: fmt.Sprint(i), Port: 22, At: now})
		f.Add(Flow{App: 1, Port: i, Dropped: true, At: now})
	}
	a := f.apps[1]
	if len(a.hosts) != 2*scanHosts || len(a.ports) != 2*scanPorts || len(a.signIn[22]) != 2*bruteHosts || len(a.refused) != 2*dropped {
		t.Error(len(a.hosts), len(a.ports), len(a.signIn[22]), len(a.refused))
	}
	later := now.Add(flowWindow + time.Second)
	f.Add(Flow{App: 1, Host: "new", Port: 22, At: later})
	f.Add(Flow{App: 1, Port: 1, Dropped: true, At: later})
	if len(a.hosts) != 1 || len(a.signIn[22]) != 1 || len(a.refused) != 1 {
		t.Error("the new ones don't count:", len(a.hosts), len(a.signIn[22]), len(a.refused))
	}
	for i := range int64(mostApps + 100) {
		f.Add(Flow{App: i + 10, Host: "x", Port: 1, At: later})
	}
	if n := len(f.apps); n != mostApps {
		t.Error(n, "apps are watched")
	}
	f.Add(Flow{App: 1 << 30, Host: "x", Port: 1, At: later.Add(flowWindow + time.Minute)})
	if f.apps[1<<30] == nil || len(f.apps) != 1 {
		t.Error("apps that do nothing any more keep new ones out:", len(f.apps))
	}
}
