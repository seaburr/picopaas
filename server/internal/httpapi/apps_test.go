package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/seaburr/picopaas/server/internal/domains"
	"github.com/seaburr/picopaas/server/internal/registry/registrytest"
	"github.com/seaburr/picopaas/server/internal/store"
)

// fakeDNS knows the domain of app 50 in oversight's data and nothing else, so no test asks the network. hook runs before
// each TXT answer: it is what happens elsewhere while a request waits for DNS.
type fakeDNS struct {
	hook func()
	err  error
}

func (f fakeDNS) TXT(_ context.Context, name string) ([]string, error) {
	if f.hook != nil {
		f.hook()
	}
	if name == "_picopaas-challenge.fifty.example.net" {
		return []string{"fifty-token"}, f.err
	}
	return nil, f.err
}

func (f fakeDNS) A(_ context.Context, name string) ([]netip.Addr, error) {
	if name == "fifty.example.net" || name == "lb.picopaas.xyz" {
		return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
	}
	return nil, nil
}

func (f fakeDNS) AAAA(context.Context, string) ([]netip.Addr, error) { return nil, nil }

// knownImages are the images of the comparisons with Python, so no test asks a registry.
const knownImages = registrytest.File("../../parity/registry.json")

// apps is a server with oversight's data. The admin owns project 50 together with user 2.
func apps(t *testing.T, env map[string]string) (c *client, admin, two string) {
	c = start(t, env)
	admin, two = c.signup("admin@example.com"), c.signup("two@example.com")
	c.signup("three@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.oversight()
	c.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (50, 1, 'owner', '2026-01-01 00:00:00')")
	return c, admin, two
}

func (c *client) app(id int) string {
	return c.text("SELECT CONCAT(status, ' ', COALESCE(custom_domain, '-'), ' ', COALESCE(custom_domain_status, '-')) FROM apps WHERE id = ?", id)
}

func TestVerifyDomain(t *testing.T) {
	c, _, two := apps(t, nil)
	verify := func() int { return c.do("POST", "/apps/50/domain/verify", "", "Cookie", two).Code }
	c.exec("UPDATE apps SET error_count = 5, error_retryable = FALSE WHERE id = 50")
	for range 2 { // the second changes no value within the same second, and must not look like a conflict
		if got := verify(); got != 200 {
			t.Fatalf("status %d", got)
		}
	}
	if got := c.app(50); got != "pending fifty.example.net active" {
		t.Error(got)
	}
	if got := c.text("SELECT error_count FROM apps WHERE id = 50"); got != "0" {
		t.Errorf("error_count %s: the reconciler would still wait", got)
	}
	c.api.dns = fakeDNS{err: domains.Error(strings.Repeat("é", 300))}
	if got := verify(); got != 200 || c.text("SELECT custom_domain_error FROM apps WHERE id = 50") != strings.Repeat("é", 255) {
		t.Errorf("a long message: %d", got)
	}
	c.api.dns = fakeDNS{err: context.DeadlineExceeded}
	if got := verify(); got != 500 {
		t.Errorf("an unexpected DNS error: status %d", got)
	}
}

// What DNS says only counts for the domain and token it was asked about, and never starts a suspended app (K252, K253).
func TestVerifyDomainRaces(t *testing.T) {
	for change, want := range map[string]string{
		"custom_domain = 'other.example.net'": "running other.example.net pending",
		"custom_domain_token = 'another'":     "running fifty.example.net pending",
		"status = 'suspended'":                "suspended fifty.example.net pending",
		"deleted_at = '2026-01-01 00:00:00'":  "running fifty.example.net pending",
		"custom_domain = NULL, custom_domain_status = NULL, custom_domain_token = NULL": "running - -",
	} {
		c, _, two := apps(t, nil)
		c.api.dns = fakeDNS{hook: func() { c.exec("UPDATE apps SET " + change + " WHERE id = 50") }}
		c.want(409, c.do("POST", "/apps/50/domain/verify", "", "Cookie", two))
		if got := c.app(50); got != want {
			t.Errorf("%s: now %q, want %q", change, got, want)
		}
		if n := c.text("SELECT COUNT(*) FROM audit_log WHERE action = 'app.domain.verify'"); n != "0" {
			t.Errorf("%s: logged as verified", change)
		}
	}
	// a failed check says nothing about a domain that has replaced the one it was for
	c, _, two := apps(t, nil)
	c.api.dns = fakeDNS{err: domains.Error("No."), hook: func() { c.exec("UPDATE apps SET custom_domain_token = 'another' WHERE id = 50") }}
	c.want(200, c.do("POST", "/apps/50/domain/verify", "", "Cookie", two))
	if got := c.text("SELECT COALESCE(custom_domain_error, 'none') FROM apps WHERE id = 50"); got != "none" {
		t.Error(got)
	}
}

func TestDomainsSwitchedOff(t *testing.T) {
	c, _, two := apps(t, map[string]string{"CUSTOM_DOMAINS_ENABLED": "0"})
	c.want(404, c.do("PUT", "/apps/50/domain", `{"host":"a.example.net"}`, "Cookie", two))
	c.want(404, c.do("POST", "/apps/50/domain/verify", "", "Cookie", two))
	c.want(404, c.do("DELETE", "/apps/50/domain", "", "Cookie", two))
}

// Everything an administrator may change about a stopped app leaves it stopped.
func TestSuspendedAppsStaySuspended(t *testing.T) {
	c, admin, two := apps(t, nil)
	c.exec("UPDATE apps SET custom_domain_status = 'active' WHERE id = 50")
	c.want(200, c.do("POST", "/admin/apps/50/suspend", "", "Cookie", admin))
	for _, call := range [][3]string{{"PUT", "platform-host", `{"subdomain":"new"}`}, {"DELETE", "platform-host", ""}, {"PUT", "replicas", `{"replicas":2}`}, {"PATCH", "resources", `{"cpu_limit_m":300}`}} {
		c.want(200, c.do(call[0], "/admin/apps/50/"+call[1], call[2], "Cookie", admin))
	}
	for _, call := range [][3]string{{"DELETE", "", ""}, {"POST", "/move", `{"project_id":1}`}, {"PUT", "/domain", `{"host":"a.example.net"}`}, {"POST", "/domain/verify", ""}, {"DELETE", "/domain", ""}} {
		c.want(403, c.do(call[0], "/apps/50"+call[1], call[2], "Cookie", two))
	}
	if got := c.app(50); got != "suspended fifty.example.net active" {
		t.Error(got)
	}
	if got := c.text("SELECT replicas FROM apps WHERE id = 50"); got != "2" {
		t.Errorf("%s replicas", got)
	}
}

// Two apps that move into the last free place of a project at the same moment: one gets it (K174).
func TestMoveRace(t *testing.T) {
	c, admin, _ := apps(t, nil)
	c.exec("INSERT INTO projects (id, name, slug, is_personal, created_by, created_at, status, app_limit) VALUES (80, 'Small', 'small', FALSE, 1, '2026-01-01 00:00:00', 'active', 1)")
	c.exec("INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (80, 1, 'owner', '2026-01-01 00:00:00')")
	c.exec("UPDATE apps SET project_id = 50, name = 'b' WHERE id = 20")
	for range 5 {
		var wg sync.WaitGroup
		for _, id := range []int{20, 50} {
			wg.Go(func() { c.do("POST", fmt.Sprintf("/apps/%d/move", id), `{"project_id":80}`, "Cookie", admin) })
		}
		wg.Wait()
		if n := c.text("SELECT COUNT(*) FROM apps WHERE project_id = 80"); n != "1" {
			t.Fatalf("%s apps in a project for one", n)
		}
		c.exec("UPDATE apps SET project_id = 50 WHERE project_id = 80")
	}
}

// A secret's value never leaves the server, and neither does the token of a value that can't be read.
func TestSecretsAreMasked(t *testing.T) {
	c, _, two := apps(t, nil)
	add := func(key, token string, secret bool) {
		c.exec("INSERT INTO app_env_vars (app_id, `key`, value_encrypted, is_secret) VALUES (50, ?, ?, ?)", key, token, secret)
	}
	sealed, err := c.api.secrets.Encrypt("not-the-password")
	if err != nil {
		t.Fatal(err)
	}
	add("S", sealed, true)
	add("BROKEN", "broken-token", false)
	add("BROKEN_SECRET", "broken-token", true)
	w := c.want(200, c.do("GET", "/apps/50", "", "Cookie", two))
	if s := w.Body.String(); strings.Contains(s, "not-the-password") || strings.Contains(s, "broken-token") || strings.Contains(s, sealed) {
		t.Error(s)
	}
	var app struct {
		Env []struct {
			Key, Value    string
			Undecryptable bool
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &app); err != nil || fmt.Sprint(app.Env) != "[{BROKEN  true} {BROKEN_SECRET ******** true} {S ******** false}]" {
		t.Errorf("%v, %v", app.Env, err)
	}
	if etag := w.Header().Get("ETag"); c.do("GET", "/apps/50", "", "Cookie", two, "If-None-Match", etag).Code != 304 {
		t.Error("an unchanged app isn't a 304")
	}
}

func TestDeleteAppKeepsItsBuild(t *testing.T) {
	c, _, two := apps(t, nil)
	c.exec("INSERT INTO kaisen_builds (id, project_id, created_by, name, slug, brief, status, created_at, app_id) VALUES (7, 50, 2, 'b', 'b', 'x', 'done', ?, 50)", store.Now())
	c.exec("UPDATE apps SET kaisen_build_id = 7 WHERE id = 50")
	c.want(204, c.do("DELETE", "/apps/50", "", "Cookie", two))
	if got := c.text("SELECT CONCAT(COUNT(*), ' ', COUNT(app_id)) FROM kaisen_builds"); got != "1 0" {
		t.Errorf("builds, and builds with an app: %s", got)
	}
	c.want(404, c.do("GET", "/apps/50", "", "Cookie", two))
}

// An app keeps its newest 20 events; the events of other apps don't count.
func TestEventsAreTrimmed(t *testing.T) {
	c, admin, _ := apps(t, nil)
	for i := range 25 {
		for _, app := range []int{20, 50} {
			c.exec("INSERT INTO app_events (app_id, at, kind, message, dedupe_key) VALUES (?, ?, 'crashed', 'x', ?)", app, fmt.Sprintf("2026-01-01 00:00:%02d", i), fmt.Sprintf("%d-%d", app, i))
		}
	}
	c.want(200, c.do("PUT", "/admin/apps/50/replicas", `{"replicas":2}`, "Cookie", admin))
	if got := c.text("SELECT CONCAT(COUNT(*), ' ', COUNT(CASE WHEN kind = 'scaled' THEN 1 END), ' ', COUNT(CASE WHEN dedupe_key = '50-6' THEN 1 END), ' ', COUNT(CASE WHEN dedupe_key = '50-5' THEN 1 END)) FROM app_events WHERE app_id = 50"); got != "20 1 1 0" {
		t.Errorf("all, scaled, oldest kept, newest dropped = %s", got)
	}
	if got := c.text("SELECT COUNT(*) FROM app_events WHERE app_id = 20"); got != "25" {
		t.Errorf("the other app has %s events left", got)
	}
}
