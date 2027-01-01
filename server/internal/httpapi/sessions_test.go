package httpapi

import (
	"strings"
	"testing"
)

// A session ends when the account gets another password; the one that changed it goes on with a new cookie.
func TestSessionsEndWithThePassword(t *testing.T) {
	c := start(t, nil)
	const next = "not-the-old-password"
	admin, two := c.signup("admin@example.com"), c.signup("two@example.com")
	c.exec("UPDATE users SET status = 'active'")
	login := func(email, password string) string {
		t.Helper()
		w := c.want(200, c.do("POST", "/auth/login", `{"email":"`+email+`","password":"`+password+`"}`))
		return strings.Split(w.Header().Get("Set-Cookie"), ";")[0]
	}
	works := func(status int, cookies ...string) {
		t.Helper()
		for _, k := range cookies {
			c.want(status, c.do("GET", "/auth/me", "", "Cookie", k))
		}
	}
	change := func(old, fresh, header, value string) string {
		t.Helper()
		w := c.want(204, c.do("POST", "/auth/change-password", `{"current_password":"`+old+`","new_password":"`+fresh+`"}`, header, value))
		return strings.Split(w.Header().Get("Set-Cookie"), ";")[0]
	}

	other := login("admin@example.com", "not-the-password")
	_, key := c.key(admin, `{"scope":"full"}`)
	c.want(400, c.do("POST", "/auth/change-password", `{"current_password":"wrong-one","new_password":"`+next+`"}`, "Cookie", admin))
	works(200, admin, other) // a failed try ends nothing
	fresh := change("not-the-password", next, "Cookie", admin)
	works(401, admin, other)
	works(200, fresh, login("admin@example.com", next), two)
	c.want(200, c.do("GET", "/auth/me", "", "Authorization", "Bearer "+key)) // keys aren't sessions

	if got := change(next, "not-the-password", "Authorization", "Bearer "+key); got != "" {
		t.Error("a key got a session:", got)
	}
	works(401, fresh)

	// An administrator's reset ends the user's sessions. Their own goes on, so that they can read the new password.
	admin = login("admin@example.com", "not-the-password")
	other = login("admin@example.com", "not-the-password")
	if w := c.want(200, c.do("POST", "/admin/users/2/reset-password", "", "Cookie", admin)); w.Header().Get("Set-Cookie") != "" {
		t.Error("resetting somebody else's password set a cookie")
	}
	works(401, two)
	works(200, admin, other)
	w := c.want(200, c.do("POST", "/admin/users/1/reset-password", "", "Cookie", admin))
	works(401, admin, other)
	works(200, strings.Split(w.Header().Get("Set-Cookie"), ";")[0])
}
