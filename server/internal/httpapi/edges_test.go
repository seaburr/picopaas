package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/ratelimit"
	"github.com/seaburr/picopaas/server/internal/store"
)

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestRequestEdges(t *testing.T) {
	c := start(t, nil)
	r := httptest.NewRequest("POST", "http://localhost/auth/login", brokenBody{})
	w := httptest.NewRecorder()
	c.api.ServeHTTP(w, r)
	c.want(400, w)

	r = httptest.NewRequest("GET", "http://localhost/healthz", nil)
	for addr, want := range map[string]string{"10.1.2.3:99": "10.1.2.3", "[::1]:5": "::1", "pipe": "unknown"} {
		if r.RemoteAddr = addr; clientIP(r) != want {
			t.Errorf("%s = %s", addr, clientIP(r))
		}
	}
	r.Header["X-Forwarded-For"] = []string{"1.1.1.1", "2.2.2.2, , "}
	if clientIP(r) != "2.2.2.2" {
		t.Errorf("rightmost entry: %s", clientIP(r))
	}
	r.Header.Set("X-Forwarded-For", strings.Repeat("9", 500))
	if len(clientIP(r)) != 64 {
		t.Error("a long address isn't cut")
	}

	for _, err := range []error{fail(400, "x"), &ratelimit.Denied{Detail: "x"}} {
		if err.Error() != "x" {
			t.Error(err)
		}
	}
	if (pyval.Errors{{}}).Error() == "" {
		t.Error("no text")
	}
	w = httptest.NewRecorder()
	c.api.write(w, &response{status: 200, value: make(chan int)}) // a value with no JSON form is a bug: a bare 500
	c.want(500, w)
	hw := &headerWriter{ResponseWriter: w}
	if hw.Unwrap() != http.ResponseWriter(w) {
		t.Error("Unwrap")
	}
	hw.s = c.api
	_, _ = io.WriteString(hw, "x")
	hw.WriteHeader(500) // the first status stands
	if hw.status != 200 {
		t.Errorf("status %d", hw.status)
	}

	defer func() {
		if recover() != http.ErrAbortHandler {
			t.Error("an aborted request must stay aborted")
		}
	}()
	func() {
		defer recovered(w)
		panic(http.ErrAbortHandler)
	}()
}

func TestBadOrigins(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	for _, o := range []string{"http://%zz", "http://localhost@evil.example", "http://user@localhost", ""} {
		c.want(403, c.do("PATCH", "/auth/me", "{}", "Cookie", admin, "Origin", o))
	}
}

func TestUnknownGuardLetsNobodyIn(t *testing.T) {
	c := start(t, nil)
	r := &request{Request: httptest.NewRequest("GET", "http://localhost/", nil), header: http.Header{}}
	r.Header.Set("Cookie", c.signup("admin@example.com"))
	if c.api.authorize(r, "require_something_new") == nil {
		t.Error("a guard nobody wrote let the admin in")
	}
}

// Every path parameter of every route is validated before anything is looked up.
func TestBadIDs(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	for _, r := range routes {
		if !strings.Contains(r.path, "_id}") {
			continue
		}
		path := r.path
		for _, p := range []string{"{project_id}", "{user_id}", "{invite_id}", "{key_id}"} {
			path = strings.ReplaceAll(path, p, "x")
		}
		w := c.want(422, c.do(r.method, path, `{}`, "Cookie", admin))
		if !strings.Contains(w.Body.String(), "int_parsing") {
			t.Errorf("%s %s: %s", r.method, path, w.Body)
		}
	}
}

// Every route, called by everyone who must not get in.
func TestEveryGuard(t *testing.T) {
	c := start(t, map[string]string{"ROOT_MANAGEMENT_KEY": strings.Repeat("root-key-for-tests-", 2)})
	admin, user := c.signup("admin@example.com"), c.signup("two@example.com")
	_, key := c.key(admin, "")
	_, read := c.key(admin, `{"scope":"read"}`)
	bearer := func(k string) []string { return []string{"Authorization", "Bearer " + k} }
	n := 0
	for _, r := range routes {
		path := r.path
		for _, p := range []string{"{project_id}", "{user_id}", "{invite_id}", "{key_id}", "{token}"} {
			path = strings.ReplaceAll(path, p, "1")
		}
		n++ // an address of its own: made-up keys are throttled by address
		from := []string{"X-Forwarded-For", fmt.Sprintf("10.0.0.%d", n)}
		code := func(h ...string) int { return c.do(r.method, path, "{}", append(h, from...)...).Code }
		if r.guard == public || r.guard == kaisenOpen {
			continue
		}
		if got := code(); got != 401 {
			t.Errorf("%s %s without a login: %d", r.method, path, got)
		}
		if got := code(bearer("nope")...); got != 401 {
			t.Errorf("%s %s with a made-up key: %d", r.method, path, got)
		}
		if r.guard == rootKey {
			if got := code("Cookie", admin); got != 401 {
				t.Errorf("%s %s with an admin login: %d", r.method, path, got)
			}
			continue
		}
		if r.guard != currentUser {
			if got := code("Cookie", user); got != 403 {
				t.Errorf("%s %s as a pending user: %d", r.method, path, got)
			}
		}
		if !safeMethod(r.method) {
			if got := code(bearer(read)...); got != 403 {
				t.Errorf("%s %s with a read-only key: %d", r.method, path, got)
			}
		}
		switch r.guard {
		case sessionAuth, sessionUser, adminSession, adminAction:
			if got := code(bearer(key)...); got != 403 {
				t.Errorf("%s %s with an API key: %d", r.method, path, got)
			}
		}
		if strings.HasPrefix(r.path, "/admin/") {
			c.exec("UPDATE users SET status = 'active' WHERE id = 2")
			if got := code("Cookie", user); got != 403 {
				t.Errorf("%s %s as an ordinary user: %d", r.method, path, got)
			}
			c.exec("UPDATE users SET status = 'pending' WHERE id = 2")
		}
	}
}

func TestLoginThrottleByAddress(t *testing.T) {
	c := start(t, map[string]string{"LOGIN_IP_MAX_FAILS": "3"})
	c.signup("admin@example.com")
	login := func(email, pw, ip string) int {
		return c.do("POST", "/auth/login", `{"email":"`+email+`","password":"`+pw+`"}`, "X-Forwarded-For", ip).Code
	}
	for _, who := range []string{"a@example.com", "b@example.com", "admin@example.com"} { // spraying many accounts, real or not
		if got := login(who, "wrong-one", "9.9.9.9"); got != 401 {
			t.Fatalf("%s: %d", who, got)
		}
	}
	if got := login("admin@example.com", "not-the-password", "9.9.9.9"); got != 429 {
		t.Errorf("the address isn't locked: %d", got)
	}
	if got := login("admin@example.com", "not-the-password", "8.8.8.8"); got != 200 {
		t.Errorf("everyone else is locked too: %d", got)
	}
	for i := range config.LoginEmailMaxFails {
		if got := login("ghost@example.com", "wrong-one", fmt.Sprintf("7.7.7.%d", i)); got != 401 {
			t.Fatalf("an unknown account answers differently: %d", got)
		}
	}
	if got := login("ghost@example.com", "wrong-one", "7.7.7.99"); got != 429 {
		t.Errorf("an unknown account is never locked, which gives it away: %d", got)
	}
	c.api.cfg.RateLimit = false
	if got := login("admin@example.com", "not-the-password", "9.9.9.9"); got != 200 {
		t.Errorf("RATE_LIMIT_ENABLED=0 still throttles: %d", got)
	}
}

func TestRejectedLogin(t *testing.T) {
	c := start(t, nil)
	c.signup("admin@example.com")
	c.signup("two@example.com")
	c.exec("UPDATE users SET status = 'rejected' WHERE id = 2")
	c.want(401, c.do("POST", "/auth/login", `{"email":"two@example.com","password":"wrong-one"}`)) // says nothing before the password is right
	w := c.want(403, c.do("POST", "/auth/login", `{"email":"two@example.com","password":"not-the-password"}`))
	if w.Header().Get("Set-Cookie") != "" {
		t.Error("a rejected account got a session")
	}
	c.exec("UPDATE users SET status = 'deleted' WHERE id = 2")
	c.want(401, c.do("POST", "/auth/login", `{"email":"two@example.com","password":"not-the-password"}`))
	c.exec("UPDATE users SET status = 'strange' WHERE id = 1")
}

func TestCaps(t *testing.T) {
	c := start(t, map[string]string{"MAX_ACTIVE_API_KEYS_PER_USER": "1", "MAX_PENDING_INVITES_PER_PROJECT": "1", "MAX_PROJECT_MEMBERS": "1", "MAX_PROJECTS_PER_USER": "1"})
	admin, two := c.signup("admin@example.com"), c.signup("two@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.key(admin, "")
	c.want(409, c.do("POST", "/api/keys", "", "Cookie", admin))
	c.want(201, c.do("POST", "/projects", `{"name":"A"}`, "Cookie", admin))
	c.want(403, c.do("POST", "/projects", `{"name":"B"}`, "Cookie", admin))
	c.want(201, c.do("POST", "/projects/3/invites", `{}`, "Cookie", admin))
	c.want(403, c.do("POST", "/projects/3/invites", `{}`, "Cookie", admin))
	c.exec("UPDATE project_invites SET token_hash = ?", tokenHash("full"))
	c.want(403, c.do("POST", "/invites/full/accept", "", "Cookie", two)) // the project is full
	c.exec("INSERT INTO apps (owner_id, project_id, name, hostname, image, port, want_db, want_storage, status, created_at) VALUES (1, 3, 'a', 'h', 'x', 80, FALSE, FALSE, 'running', ?)", store.Now())
	c.want(409, c.do("DELETE", "/projects/3", "", "Cookie", admin)) // it still has an app
}

func TestDatabaseEngines(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	c.exec("INSERT INTO db_servers (id, name, engine, host, port, admin_user, admin_password_encrypted, max_databases, status, created_at) VALUES " +
		"(1, 'm', 'mysql', 'h', 1, 'u', 'x', 5, 'active', '2026-01-01'), (2, 'p', 'pg', 'h', 1, 'u', 'x', 5, 'active', '2026-01-01'), (3, 'full', 'pg', 'h', 1, 'u', 'x', 0, 'active', '2026-01-01')")
	if w := c.want(200, c.do("GET", "/auth/me", "", "Cookie", admin)); !strings.Contains(w.Body.String(), `"db_engines":["mysql","pg"]`) {
		t.Error(w.Body)
	}
	c.exec("UPDATE db_servers SET status = 'draining' WHERE id != 3")
	if w := c.want(200, c.do("GET", "/auth/me", "", "Cookie", admin)); !strings.Contains(w.Body.String(), `"db_engines":[]`) {
		t.Error(w.Body)
	}
}

func TestInviteForSomeoneElse(t *testing.T) {
	c := start(t, nil)
	admin, two := c.signup("admin@example.com"), c.signup("two@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.want(201, c.do("POST", "/projects", `{"name":"A"}`, "Cookie", admin))
	c.want(201, c.do("POST", "/projects/3/invites", `{"email":"three@example.com"}`, "Cookie", admin))
	c.exec("UPDATE project_invites SET token_hash = ?", tokenHash("theirs"))
	c.want(403, c.do("POST", "/invites/theirs/accept", "", "Cookie", two))
	c.exec("UPDATE project_invites SET email = 'TWO@example.com'")
	c.want(404, c.do("PATCH", "/projects/3/members/2", `{"role":"owner"}`, "Cookie", admin))
}

func TestRootKeyOff(t *testing.T) {
	c := start(t, nil)
	w := c.want(404, c.do("POST", "/root/admin-reset", "{", "Authorization", "Bearer x"))
	if strings.Contains(w.Body.String(), "root") {
		t.Error(w.Body)
	}
	on := start(t, map[string]string{"ROOT_MANAGEMENT_KEY": strings.Repeat("root-key-for-tests-", 2)})
	auth := "Bearer " + strings.Repeat("root-key-for-tests-", 2)
	w = on.want(422, on.do("POST", "/root/admin-reset", `{"email": hunter-two}`, "Authorization", auth))
	if strings.Contains(w.Body.String(), "hunter-two") {
		t.Errorf("the body is echoed: %s", w.Body)
	}
	on.want(422, on.do("POST", "/root/admin-reset", `{"email": 5}`, "Authorization", auth))
	on.want(409, on.do("POST", "/root/admin-reset", ``, "Authorization", auth))
}

func TestOldKeyWithoutScope(t *testing.T) {
	c := start(t, nil)
	_, key := c.key(c.signup("admin@example.com"), "")
	c.exec("UPDATE api_keys SET scope = ''")
	c.want(201, c.do("POST", "/projects", `{"name":"A"}`, "Authorization", "Bearer "+key))
}

func TestSnowing(t *testing.T) {
	for day, want := range map[string]bool{"2026-12-23T23:59:59Z": false, "2026-12-24T00:00:00Z": true, "2026-12-31T12:00:00Z": true, "2027-01-01T23:59:59Z": true, "2027-01-02T00:00:00Z": false,
		"2026-07-01T00:00:00Z": false, "2027-01-02T00:30:00+01:00": true} {
		now, err := time.Parse(time.RFC3339, day)
		if err != nil {
			t.Fatal(err)
		}
		if snowing(true, now) != want || snowing(false, now) {
			t.Errorf("%s: %v, and %v when it is off", day, snowing(true, now), snowing(false, now))
		}
	}
}
