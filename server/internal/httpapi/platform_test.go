package httpapi

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/store"
)

// flagged has alerts about app 50 and one about nothing, what it used lately, a second database server, and a pod of the platform.
func (c *client) flagged() {
	c.t.Helper()
	now := store.Now()
	for i, a := range []struct {
		kind, severity string
		about, app     any
		acked          any
	}{
		{"cpu_pinned", "medium", "app", "50", nil}, {"outbound_host_scan", "high", "app", "50", nil}, {"proxy_traffic", "low", "app", "50", now}, {"login_pressure", "medium", nil, nil, nil},
	} {
		c.exec("INSERT INTO security_alerts (id, kind, severity, subject_type, subject_id, message, evidence, first_seen, last_seen, `count`, dedupe_key, acknowledged_at) "+
			"VALUES (?, ?, ?, ?, ?, 'Look.', '{\"app_id\": 50}', ?, ?, 1, ?, ?)", i+1, a.kind, a.severity, a.about, a.app, now.Ago(time.Hour), now.Ago(time.Duration(i)*time.Minute), a.kind, a.acked)
	}
	for i := range 3 {
		c.exec("INSERT INTO app_traffic_samples (app_id, ts, rx_bytes, tx_bytes) VALUES (50, ?, ?, ?)", now.Ago(time.Duration(9-i)*time.Minute), 100*i, 10*i)
		c.exec("INSERT INTO app_metric_samples (app_id, ts, cpu_m, mem_mi, pods, per_pod) VALUES (50, ?, 5, 7, 2, '{}')", now.Ago(time.Duration(9-i)*time.Minute))
	}
	c.exec("INSERT INTO db_servers (id, name, host, port, admin_user, admin_password_encrypted, status, engine, max_databases, created_at) " +
		"VALUES (2, 'spare', 'spare', 3306, 'x', 'x', 'full', 'mysql', 0, '2026-01-01 00:00:00')")
	if c.db.Dialect == store.Postgres {
		c.text("SELECT setval(pg_get_serial_sequence('db_servers', 'id'), 1000)")
		c.text("SELECT setval(pg_get_serial_sequence('security_alerts', 'id'), 1000)")
	}
	c.cluster.Put("/api/v1/namespaces/traefik/pods/t-0", kubetest.Object{"metadata": kubetest.Object{"name": "t-0", "namespace": "traefik"},
		"spec": kubetest.Object{"containers": []any{kubetest.Object{"name": "traefik"}}}, "status": kubetest.Object{"phase": "Running"}})
	c.cluster.Log("traefik", "t-0", "traefik", false, "hello\npassword=not-the-password\n")
}

func decoded[T any](t *testing.T, raw []byte) (v T) {
	t.Helper()
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAlerts(t *testing.T) {
	c, admin, _ := running(t)
	c.flagged()
	type alert struct {
		ID           int64
		Kind         string
		Acknowledged any `json:"acknowledged_by"`
		Evidence     map[string]any
	}
	kinds := func(path string) (out []string) {
		for _, a := range decoded[[]alert](t, c.want(200, c.do("GET", path, "", "Cookie", admin)).Body.Bytes()) {
			out = append(out, a.Kind)
		}
		return out
	}
	if got := kinds("/admin/security-alerts"); !slices.Equal(got, []string{"cpu_pinned", "outbound_host_scan", "login_pressure"}) {
		t.Error(got) // the newest first
	}
	if got := kinds("/admin/security-alerts?status=all"); len(got) != 4 {
		t.Error(got)
	}
	c.want(404, c.do("POST", "/admin/security-alerts/99/acknowledge", "", "Cookie", admin))
	for range 2 { // the second time changes nothing
		a := decoded[alert](t, c.want(200, c.do("POST", "/admin/security-alerts/1/acknowledge", "", "Cookie", admin)).Body.Bytes())
		if a.Acknowledged != 1.0 || a.Evidence["app_id"] != 50.0 {
			t.Errorf("%+v", a)
		}
	}
	if n := c.text("SELECT COUNT(*) FROM audit_log WHERE action = 'security_alert.acknowledge'"); n != "1" {
		t.Error("audited", n, "times")
	}
	if key := c.text("SELECT dedupe_key FROM security_alerts WHERE id = 1"); key != "cpu_pinned#ack1" {
		t.Error(key)
	}
	if got := c.want(200, c.do("GET", "/admin/security-alerts/summary", "", "Cookie", admin)).Body.String(); got != `{"open":2}` {
		t.Error(got)
	}
}

func TestAbusePages(t *testing.T) {
	c, admin, _ := running(t)
	c.flagged()
	type summary struct {
		Open     int
		Severity map[string]int            `json:"by_severity"`
		Kinds    map[string]map[string]int `json:"by_kind"`
		Day      int                       `json:"apps_flagged_24h"`
	}
	s := decoded[summary](t, c.want(200, c.do("GET", "/admin/abuse/summary", "", "Cookie", admin)).Body.Bytes())
	if s.Open != 2 || s.Severity["high"] != 1 || s.Severity["low"] != 0 || s.Kinds["cpu_pinned"]["total"] != 1 || len(s.Kinds) != len(abuseKinds) || s.Day != 1 {
		t.Errorf("%+v", s)
	}
	type row struct {
		ID     int64  `json:"app_id"`
		Worst  string `json:"max_severity"`
		Open   int    `json:"open_alerts"`
		Alerts []any
	}
	rows := decoded[[]row](t, c.want(200, c.do("GET", "/admin/abuse/apps", "", "Cookie", admin)).Body.Bytes())
	if len(rows) != 1 || rows[0].ID != 50 || rows[0].Worst != "high" || rows[0].Open != 2 || len(rows[0].Alerts) != 2 {
		t.Errorf("%+v", rows)
	}
	type detail struct {
		CPU []struct {
			Limit int `json:"limit_m"`
		}
		Traffic []struct {
			RX int `json:"rx_bytes"`
		}
		Alerts []any
	}
	d := decoded[detail](t, c.want(200, c.do("GET", "/admin/abuse/apps/50", "", "Cookie", admin)).Body.Bytes())
	if len(d.CPU) != 3 || d.CPU[0].Limit != 2*int(c.api.cfg.CPULimitM) || len(d.Traffic) != 2 || d.Traffic[1].RX != 100 || len(d.Alerts) != 3 {
		t.Errorf("%+v", d)
	}
	c.want(404, c.do("GET", "/admin/abuse/apps/999", "", "Cookie", admin))
	c.want(404, c.do("POST", "/admin/abuse/apps/999/acknowledge-all", "", "Cookie", admin))
	if got := c.want(200, c.do("POST", "/admin/abuse/apps/50/acknowledge-all", "", "Cookie", admin)).Body.String(); got != `{"acknowledged":2}` {
		t.Error(got)
	}
	if got := c.want(200, c.do("GET", "/admin/abuse/apps", "", "Cookie", admin)).Body.String(); got != "[]" {
		t.Error(got)
	}
	// a deleted app stays on the page while there are alerts, without its numbers
	c.exec("UPDATE apps SET deleted_at = ? WHERE id = 50", store.Now())
	if d := decoded[detail](t, c.want(200, c.do("GET", "/admin/abuse/apps/50", "", "Cookie", admin)).Body.Bytes()); len(d.CPU)+len(d.Traffic) != 0 || len(d.Alerts) != 3 {
		t.Errorf("%+v", d)
	}
}

func certificatePEM(t *testing.T) string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1)}, &x509.Certificate{SerialNumber: big.NewInt(1)}, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// TestDatabaseServers: nothing about a server is stored until it accepted the login, and its password is never told.
func TestDatabaseServers(t *testing.T) {
	c, admin, _ := running(t)
	c.flagged()
	c.services.Refused = map[string]string{"no.example.com": "authentication failed"}
	send := func(status int, method, path, body string) string {
		t.Helper()
		w := c.want(status, c.do(method, path, body, "Cookie", admin))
		if strings.Contains(w.Body.String(), "not-the") {
			t.Errorf("%s %s tells the password: %s", method, path, w.Body)
		}
		return w.Body.String()
	}
	body := func(name, host string) string {
		return fmt.Sprintf(`{"name":%q,"host":%q,"admin_user":"root","admin_password":"not-the-first","max_databases":4}`, name, host)
	}
	password := func(id int64) string {
		plain, err := c.api.secrets.Decrypt(c.text("SELECT admin_password_encrypted FROM db_servers WHERE id = ?", id))
		if err != nil {
			t.Fatal(err)
		}
		return plain
	}
	if got := send(422, "POST", "/admin/db-servers", body("new", "no.example.com")); !strings.Contains(got, "Couldn't connect to no.example.com:3306 as root: authentication failed") {
		t.Error(got)
	}
	if n := c.text("SELECT COUNT(*) FROM db_servers"); n != "2" {
		t.Error(n, "servers after a refusal")
	}
	id := decoded[struct{ ID int64 }](t, []byte(send(201, "POST", "/admin/db-servers", body("new", "db.example.com")))).ID
	if password(id) != "not-the-first" || !slices.Contains(c.services.Calls(), "ping 0 db.example.com not-the-first") {
		t.Error("stored another password, or never tried this one")
	}
	send(409, "POST", "/admin/db-servers", body("new", "db.example.com"))
	at := fmt.Sprintf("/admin/db-servers/%d", id)

	c.services.Calls()
	send(200, "PATCH", at, `{"status":"draining","max_databases":8,"flavor":"rds"}`)
	if calls := c.services.Calls(); len(calls) > 0 {
		t.Error("a change of status asked the server:", calls)
	}
	ca, err := json.Marshal(certificatePEM(t))
	if err != nil {
		t.Fatal(err)
	}
	send(200, "PATCH", at, `{"ca_cert":`+string(ca)+`}`)
	send(200, "PATCH", at, `{"ca_cert":`+string(ca)+`}`) // the same again needs no try
	if calls := c.services.Calls(); !slices.Equal(calls, []string{"ping 0 db.example.com not-the-first"}) {
		t.Error(calls)
	}
	send(422, "PATCH", at, `{"ca_cert":"-----BEGIN CERTIFICATE-----\nx"}`)
	send(200, "PATCH", at, `{"admin_password":"not-the-second"}`)
	c.services.Refused["db.example.com"] = "connection timed out"
	send(422, "PATCH", at, `{"admin_password":"not-the-third","max_databases":1}`)
	if got := c.text("SELECT max_databases FROM db_servers WHERE id = ?", id); password(id) != "not-the-second" || got != "8" {
		t.Error("a refused change was stored")
	}
	if got := c.audited("dbserver.update"); strings.Contains(got, "not-the") {
		t.Error(got)
	}
	send(404, "PATCH", "/admin/db-servers/999", `{}`)
	send(404, "DELETE", "/admin/db-servers/999", "")
	send(409, "DELETE", "/admin/db-servers/1", "") // app 50 has its database there
	send(204, "DELETE", at, "")
	type out struct {
		Name string
		Used int
		Pct  float64
		Warn bool
	}
	got := decoded[[]out](t, []byte(send(200, "GET", "/admin/db-servers", "")))
	if want := []out{{"main", 1, 2, false}, {"spare", 0, 100, true}}; !slices.Equal(got, want) {
		t.Errorf("%+v", got)
	}
}

func TestPlatformLogs(t *testing.T) {
	c, admin, _ := running(t)
	c.flagged()
	get := func(status int, path string) string {
		t.Helper()
		return c.want(status, c.do("GET", "/admin/health/logs"+path, "", "Cookie", admin)).Body.String()
	}
	if got := get(200, "/pods"); !strings.Contains(got, `"name":"t-0"`) || strings.Contains(got, "app-50") {
		t.Error("an app's pod is on the list, or the platform's isn't:", got)
	}
	if got := get(200, "?"+oneLog); !strings.Contains(got, `"hello"`) || strings.Contains(got, "not-the-password") {
		t.Error(got)
	}
	if got := get(200, "?tail=1&"+oneLog); strings.Contains(got, "hello") {
		t.Error("more lines than asked for:", got)
	}
	get(403, "?namespace=app-50&pod=web&container=app") // an app's log is for its team
	get(404, "?namespace=traefik&pod=t-1&container=traefik")
	get(422, "?namespace=traefik&pod=..%2Fx&container=traefik")
	w := c.want(200, c.do("GET", "/admin/health/logs/download?"+oneLog, "", "Cookie", admin))
	if got := w.Header().Get("Content-Disposition"); got != `attachment; filename="traefik_t-0_traefik.log"` || !strings.HasPrefix(w.Body.String(), "hello\n") || strings.Contains(w.Body.String(), "not-the-password") {
		t.Error(got, w.Body)
	}
	if got := c.audited("platform_logs.download"); got != "container=traefik lines=2 previous=False" {
		t.Error(got)
	}
	// the newest lines that fit
	c.cluster.Log("traefik", "t-0", "traefik", false, strings.Repeat(strings.Repeat("x", 1999)+"\n", 299)+"last\n")
	v := decoded[struct {
		Lines     []string
		Truncated bool
	}](t, []byte(get(200, "?tail=300&"+oneLog)))
	if n := len(v.Lines); !v.Truncated || n != viewBytes/2000+1 || v.Lines[n-1] != "last" {
		t.Error(len(v.Lines), v.Truncated)
	}
	c.cluster.Fail(func(_, path string) int {
		if strings.Contains(path, "/pods") {
			return 500
		}
		return 0
	})
	get(502, "/pods")
	get(502, "?"+oneLog)
	get(502, "/download?"+oneLog)
}
