package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/registry/registrytest"
)

const mine = `{"username":"me","token":"not-the-password"}`

// private is a server whose registries have images that only me may pull.
func private(t *testing.T) (c *client, admin, two string) {
	c, admin, two = apps(t, map[string]string{"KAISEN_RUNTIME_IMAGE": "ghcr.io/kaisen/runtime:1"})
	file := filepath.Join(t.TempDir(), "registry.json")
	doc := `{"default_size_bytes":1000,"default_user":"10001","missing":["ghcr.io/me/app:none"],"private":{"ghcr.io/me/app:1":"me:not-the-password","ghcr.io/me/app:2":"me:not-the-password","reg.example.com/me/app:1":"me:another"}}`
	if err := os.WriteFile(file, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	c.api.work.Images = registrytest.File(file)
	c.exec("UPDATE apps SET image = 'ghcr.io/open/app:1', image_digest = 'sha256:old', status = 'running' WHERE id = 50")
	return c, admin, two
}

// down is a registry that doesn't answer.
type down struct{}

func (down) Inspect(context.Context, string, *registry.Login) (registry.Info, error) {
	return registry.Info{}, context.DeadlineExceeded
}
func (down) Digest(context.Context, string, *registry.Login) (string, error) {
	return "", context.DeadlineExceeded
}

func (c *client) logins() string {
	return c.text("SELECT COALESCE(MIN(CONCAT(host, ' ', username)), 'none') FROM app_registry_logins WHERE app_id = 50")
}

func withLogin(image, login string) string {
	return fmt.Sprintf(`{"image":%q,"registry_login":%s}`, image, login)
}

// A private image is refused without its login, and then runs with it. The token never comes back.
func TestPrivateImage(t *testing.T) {
	c, _, two := private(t)
	patch := func(status int, body string) string {
		t.Helper()
		return c.want(status, c.do("PATCH", "/apps/50", body, "Cookie", two)).Body.String()
	}
	if s := patch(422, `{"image":"ghcr.io/me/app:1"}`); !strings.Contains(s, "add a login for its registry") {
		t.Error(s)
	}
	for _, image := range []string{"ghcr.io/me/app:1", "ghcr.io/me/app:none"} { // both look the same
		if s := patch(422, withLogin(image, `{"username":"me","token":"wrong"}`)); !strings.Contains(s, "Couldn't read that image with the login for ghcr.io") && image != "ghcr.io/me/app:none" {
			t.Error(s)
		}
	}
	if c.logins() != "none" || c.text("SELECT image FROM apps WHERE id = 50") != "ghcr.io/open/app:1" {
		t.Error("something was saved")
	}
	s := patch(200, withLogin("ghcr.io/me/app:1", mine))
	s += c.want(200, c.do("GET", "/apps/50/registry-logins", "", "Cookie", two)).Body.String()
	if strings.Contains(s, "not-the-password") || !strings.Contains(s, `[{"host":"ghcr.io","username":"me","saved_at":`) || !strings.Contains(s, `"in_use":true}]`) {
		t.Error(s)
	}
	stored := c.text("SELECT token_encrypted FROM app_registry_logins")
	if plain, err := c.api.secrets.Decrypt(stored); err != nil || plain != "not-the-password" {
		t.Error(stored, err)
	}
	if got := c.text("SELECT status FROM apps WHERE id = 50"); got != "pending" {
		t.Error(got)
	}
	patch(200, `{"image":"ghcr.io/me/app:2"}`) // with the login that is there
	if s := patch(422, `{"image":"reg.example.com/me/app:1"}`); !strings.Contains(s, "add a login") {
		t.Error("another registry got the login:", s)
	}
	if got := c.text("SELECT COUNT(*) FROM audit_log WHERE action = 'app.registry_login' AND detail = 'host=ghcr.io'"); got != "1" {
		t.Error("audited", got)
	}
	if got := c.text("SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%not-the-password%'"); got != "0" {
		t.Error("the audit log has the token")
	}
	patch(422, `{"registry_login":`+mine+`}`)
}

func TestNewAppWithPrivateImage(t *testing.T) {
	c, _, two := private(t)
	c.exec("UPDATE users SET app_limit = 50")
	body := `{"name":"new","port":8080,` + withLogin("ghcr.io/me/app:1", mine)[1:]
	c.want(201, c.do("POST", "/apps", body, "Cookie", two))
	doc, _ := json.Marshal("apiVersion: picopaas/v1\nname: by-spec\nimage: ghcr.io/me/app:1\nport: 8080\n")
	c.want(422, c.do("POST", "/apps/spec", fmt.Sprintf(`{"spec":%s}`, doc), "Cookie", two))
	c.want(200, c.do("POST", "/apps/spec", fmt.Sprintf(`{"spec":%s,"registry_login":%s}`, doc, mine), "Cookie", two))
	c.want(200, c.do("POST", "/apps/spec", fmt.Sprintf(`{"spec":%s}`, doc), "Cookie", two)) // the next time it's known
	c.want(200, c.do("POST", "/apps/spec", fmt.Sprintf(`{"spec":%s,"registry_login":%s}`, doc, mine), "Cookie", two))
	if n := c.count("SELECT COUNT(*) FROM app_registry_logins l JOIN apps a ON a.id = l.app_id WHERE a.name IN ('new', 'by-spec')"); n != 2 {
		t.Error(n)
	}
}

func TestRegistryLogin(t *testing.T) {
	c, _, two := private(t)
	put := func(status int, body string) string {
		t.Helper()
		return c.want(status, c.do("PUT", "/apps/50/registry-login", body, "Cookie", two)).Body.String()
	}
	remove := func(status int, host string) string {
		t.Helper()
		return c.want(status, c.do("DELETE", "/apps/50/registry-logins/"+host, "", "Cookie", two)).Body.String()
	}
	status := func() string { return c.text("SELECT status FROM apps WHERE id = 50") }
	running := func() { c.exec("UPDATE apps SET status = 'running' WHERE id = 50") }

	for _, bad := range []string{`{}`, `{"username":"a:b","token":"x"}`, `{"username":" ","token":"x"}`, `{"username":"a\nb","token":"x"}`, `{"username":"a","token":" "}`, `{"username":"a","token":"` + strings.Repeat("x", 4097) + `"}`} {
		put(422, bad)
	}
	put(422, `{"username":"me","token":"wrong"}`)
	c.exec("UPDATE apps SET image_update_error = 'the old token' WHERE id = 50")
	if put(200, `{"username":" me ","token":"first\n"}`); c.logins() != "ghcr.io me" || status() != "pending" || c.text("SELECT COALESCE(image_update_error, '-') FROM apps WHERE id = 50") != "-" {
		t.Error(c.logins(), status())
	}
	running()
	if put(200, mine); status() != "running" { // its pods read the secret again by themselves
		t.Error("a new token started the app again")
	}
	c.exec("UPDATE apps SET status = 'error' WHERE id = 50")
	if put(200, mine); status() != "pending" {
		t.Error("an app that couldn't pull its image isn't tried again:", status())
	}
	running()
	if remove(204, "ghcr.io"); c.logins() != "none" || status() != "pending" { // this image is public
		t.Error(c.logins(), status())
	}
	remove(404, "ghcr.io")
	remove(404, "reg.example.com:5000")

	c.want(200, c.do("PATCH", "/apps/50", withLogin("ghcr.io/me/app:1", mine), "Cookie", two))
	if s := remove(409, "ghcr.io"); !strings.Contains(s, "can't be pulled without this login") {
		t.Error(s)
	}
	running()
	c.want(200, c.do("PATCH", "/apps/50", withLogin("ghcr.io/me/app:1", mine), "Cookie", two)) // the same image again is no deployment
	if status() != "running" {
		t.Error(status())
	}
	c.want(200, c.do("PATCH", "/apps/50", `{"image":"docker.io/open/app:1"}`, "Cookie", two))
	if c.logins() != "ghcr.io me" { // for going back
		t.Error(c.logins())
	}
	running()
	if remove(204, "ghcr.io"); status() != "running" {
		t.Error("a login that wasn't used started the app again")
	}
}

// Whoever can't see the app can't use or see its login, and a stopped app stays as it is.
func TestRegistryLoginAccess(t *testing.T) {
	c, _, two := private(t)
	three := c.signup("four@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.want(200, c.do("PUT", "/apps/50/registry-login", mine, "Cookie", two))
	all := func(status int, cookie string) {
		t.Helper()
		c.want(status, c.do("PUT", "/apps/50/registry-login", mine, "Cookie", cookie))
		c.want(status, c.do("DELETE", "/apps/50/registry-logins/ghcr.io", "", "Cookie", cookie))
	}
	all(404, three)
	c.want(404, c.do("GET", "/apps/50/registry-logins", "", "Cookie", three))
	c.exec("UPDATE apps SET status = 'suspended' WHERE id = 50")
	all(403, two)
	c.exec("UPDATE apps SET status = 'running', deleted_at = '2026-01-01 00:00:00' WHERE id = 50")
	all(404, two)
}

func TestRegistryLoginRaces(t *testing.T) {
	for _, call := range []func(c *client, two string) int{
		func(c *client, two string) int {
			return c.do("PUT", "/apps/50/registry-login", mine, "Cookie", two).Code
		},
		func(c *client, two string) int {
			return c.do("DELETE", "/apps/50/registry-logins/ghcr.io", "", "Cookie", two).Code
		},
	} {
		c, _, two := private(t)
		c.want(200, c.do("PUT", "/apps/50/registry-login", mine, "Cookie", two))
		c.api.work.Images = slowImages{knownImages, func() { c.exec("UPDATE apps SET image = 'ghcr.io/me/app:1' WHERE id = 50") }}
		if got := call(c, two); got != 409 || c.logins() != "ghcr.io me" {
			t.Error(got, c.logins())
		}
	}
}

func TestRegistryLoginFaults(t *testing.T) {
	c, _, two := private(t)
	c.want(200, c.do("PUT", "/apps/50/registry-login", mine, "Cookie", two))
	c.exec("UPDATE app_registry_logins SET token_encrypted = 'broken'")
	if s := c.want(422, c.do("PATCH", "/apps/50", `{"image":"ghcr.io/me/app:1"}`, "Cookie", two)).Body.String(); !strings.Contains(s, "can't be read any more") {
		t.Error(s)
	}
	c.want(200, c.do("PATCH", "/apps/50", `{"image":"ghcr.io/kaisen/runtime:1"}`, "Cookie", two)) // public for certain, so its login doesn't matter
	c.exec("UPDATE apps SET image = 'down.example.com/a:1' WHERE id = 50")
	c.api.work.Images = down{}
	c.exec("UPDATE app_registry_logins SET host = 'down.example.com'")
	if got := c.do("DELETE", "/apps/50/registry-logins/down.example.com", "", "Cookie", two).Code; got != http.StatusBadGateway {
		t.Error(got)
	}
	for range 40 {
		c.do("PUT", "/apps/50/registry-login", `{"username":"me","token":"guess"}`, "Cookie", two)
	}
	c.want(429, c.do("PUT", "/apps/50/registry-login", mine, "Cookie", two))
}

// The deploy hook pulls with the saved login, too.
func TestHookWithPrivateImage(t *testing.T) {
	c, _, two := private(t)
	c.want(200, c.do("PATCH", "/apps/50", withLogin("ghcr.io/me/app:1", mine), "Cookie", two))
	var hook struct{ URL string }
	if err := json.Unmarshal(c.want(201, c.do("POST", "/apps/50/deploy-hook", "", "Cookie", two)).Body.Bytes(), &hook); err != nil {
		t.Fatal(err)
	}
	path := hook.URL[strings.Index(hook.URL, "/hooks/"):]
	c.want(200, c.do("POST", path, `{"tag":"2"}`))
	c.exec("UPDATE app_registry_logins SET token_encrypted = ?", c.seal("wrong"))
	if s := c.want(422, c.do("POST", path, "")).Body.String(); !strings.Contains(s, "can't read this image any more") {
		t.Error(s)
	}
}

// Errors repeat what was sent, except for a login.
func TestBadLoginsAreNotRepeated(t *testing.T) {
	c, _, two := writers(t, nil)
	long := strings.Repeat("x", 5000)
	for _, login := range []string{`{"token":"not-the-password"}`, `{"username":"me","token":"not-the-password` + long + `"}`, `["not-the-password"]`, `"not-the-password"`, `{"username":"a:b","token":"not-the-password","more":"not-the-password"}`} {
		for _, call := range [][3]string{{"PUT", "/apps/50/registry-login", login}, {"PATCH", "/apps/50", `{"name":5,"registry_login":` + login + `}`},
			{"POST", "/apps", `{"registry_login":` + login + `}`}, {"POST", "/apps/spec", `{"registry_login":` + login + `}`}} {
			w := c.do(call[0], call[1], call[2], "Cookie", two)
			if w.Code != 422 || strings.Contains(w.Body.String(), "not-the-password") {
				t.Errorf("%s %s %.60s: %d %.300s", call[0], call[1], login, w.Code, w.Body)
			}
		}
	}
}
