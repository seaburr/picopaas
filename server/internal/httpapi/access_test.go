package httpapi

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// TestAccess calls every route as somebody who may not use it, with requests that work for those who may. So a new route
// that forgets to ask whose app it is about fails here.
func TestAccess(t *testing.T) {
	a := newAttack(t)
	a.ready()
	a.exec("DELETE FROM auth_throttle")
	stranger, waiting := a.signup("stranger@example.com"), a.signup("waiting@example.com")
	a.exec("UPDATE users SET status = 'active' WHERE email = 'stranger@example.com'")
	key := func(scope string) string {
		body := a.want201("POST", "/api/keys", `{"name":"x","scope":"`+scope+`"}`, "Cookie", a.admin)
		return "Bearer " + find(body, `"key":"`)
	}
	read := key("read")
	about := []string{"{app_id}", "{project_id}", "{build_id}"}                                                                             // team 50's
	others := map[string]bool{"POST /apps": true, "POST /apps/spec": true, "POST /kaisen/builds": true, "POST /kaisen/improve-brief": true, // name the project in their bodies
		"GET /apps": false, "GET /kaisen/builds": false, "GET /kaisen/spend": false} // and in the query; an empty list is fine
	tried := 0
	for _, r := range routes {
		name := r.method + " " + r.path
		if r.guard == public || r.guard == kaisenOpen || r.guard == rootKey {
			continue
		}
		body, path := bodies[name], fillPath(r.path)+"?"+needed[name]+"project_id=50"
		call := func(who string, want []int, headers ...string) {
			t.Helper()
			tried++
			a.sent++
			w := a.do(r.method, path, body, append([]string{"X-Forwarded-For", fmt.Sprintf("10.0.%d.%d", a.sent>>8, a.sent&255)}, headers...)...)
			if !slices.Contains(want, w.Code) {
				t.Errorf("%s as %s: %d, want %v: %.200s", name, who, w.Code, want, w.Body)
			}
			if strings.Contains(w.Body.String(), "not-the-") || strings.Contains(w.Body.String(), "fifty.example.net") {
				t.Errorf("%s shows %s what isn't theirs: %.300s", name, who, w.Body)
			}
		}
		call("nobody", []int{401})
		if r.guard != currentUser {
			call("somebody who waits for approval", []int{403}, "Cookie", waiting)
		}
		admins := r.guard == platformAdmin || r.guard == adminSession || r.guard == adminAction || r.guard == adminStop
		writes, named := others[name]
		switch {
		case admins:
			call("a user", []int{403}, "Cookie", stranger)
		case slices.ContainsFunc(about, func(p string) bool { return strings.Contains(r.path, p) }) || writes:
			call("a stranger", []int{403, 404}, "Cookie", stranger)
		case named:
			call("a stranger", []int{200, 403, 404}, "Cookie", stranger)
		}
		if !safeMethod(r.method) && !strings.HasSuffix(r.path, "/storage/presign") {
			call("a read-only key", []int{403}, "Authorization", read)
		}
	}
	if tried < 500 {
		t.Error("only", tried, "calls")
	}
	a.unchanged("somebody")
	if n := a.count("SELECT COUNT(*) FROM app_runs WHERE id > 1") + a.count("SELECT COUNT(*) FROM apps WHERE id > 67"); n != 0 {
		t.Error("they made", n, "things")
	}
}

func find(s, after string) string {
	_, s, _ = strings.Cut(s, after)
	s, _, _ = strings.Cut(s, `"`)
	return s
}

func (c *client) want201(method, path, body string, headers ...string) string {
	c.t.Helper()
	return c.want(201, c.do(method, path, body, headers...)).Body.String()
}
