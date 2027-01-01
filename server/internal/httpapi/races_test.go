package httpapi

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/seaburr/picopaas/server/internal/config"
)

// together sends n requests at the same time and returns how many got each status.
func together(n int, send func(i int) int) map[int]int {
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := range n {
		wg.Go(func() { codes[i] = send(i) })
	}
	wg.Wait()
	out := map[int]int{}
	for _, c := range codes {
		out[c]++
	}
	return out
}

// Limits hold when many requests come at once: each counts what is there and then adds to it.
func TestLimitsTogether(t *testing.T) {
	c := start(t, map[string]string{"MAX_PROJECTS_PER_USER": "3", "MAX_ACTIVE_API_KEYS_PER_USER": "3", "MAX_PENDING_INVITES_PER_PROJECT": "3"})
	c.signup("admin@example.com")
	u := c.signup("u@example.com")
	c.exec("UPDATE users SET status = 'active'")
	post := func(path, body string) int { return c.do("POST", path, body, "Cookie", u).Code }

	if got := together(15, func(i int) int { return post("/projects", fmt.Sprintf(`{"name":"p%d"}`, i)) }); got[201] != 3 || got[403] != 12 {
		t.Errorf("projects: %v", got)
	}
	if got := together(15, func(int) int { return post("/api/keys", `{}`) }); got[201] != 3 || got[409] != 12 {
		t.Errorf("keys: %v", got)
	}
	shared := c.text("SELECT MIN(id) FROM projects WHERE is_personal = FALSE")
	if got := together(15, func(int) int { return post("/projects/"+shared+"/invites", `{}`) }); got[201] != 3 || got[403] != 12 {
		t.Errorf("invites: %v", got)
	}
	if got := together(40, func(int) int {
		return c.do("POST", "/auth/login", `{"email":"admin@example.com","password":"wrong-password"}`).Code
	}); got[401] > config.LoginEmailMaxFails || got[401]+got[429] != 40 {
		t.Errorf("logins: %v", got)
	}
}

// A project that is deleted while an app is created in it, or moved to it, must not keep the app: nobody would see it, and it
// would count against no limit.
func TestDeletingAProjectTogether(t *testing.T) {
	c := start(t, map[string]string{"MAX_PROJECTS_PER_USER": "500"})
	c.signup("admin@example.com")
	u := c.signup("u@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.exec("UPDATE users SET app_limit = 50")
	for i := range 30 {
		var p, moving struct{ ID int64 }
		w := c.want(201, c.do("POST", "/projects", fmt.Sprintf(`{"name":"p%d"}`, i), "Cookie", u))
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 {
			w := c.want(201, c.do("POST", "/apps", fmt.Sprintf(`{"name":"m%d","image":"x","port":8080}`, i), "Cookie", u))
			if err := json.Unmarshal(w.Body.Bytes(), &moving); err != nil {
				t.Fatal(err)
			}
		}
		together(2, func(n int) int {
			switch {
			case n == 0:
				return c.do("DELETE", fmt.Sprintf("/projects/%d", p.ID), "", "Cookie", u).Code
			case moving.ID != 0:
				return c.do("POST", fmt.Sprintf("/apps/%d/move", moving.ID), fmt.Sprintf(`{"project_id":%d}`, p.ID), "Cookie", u).Code
			}
			return c.do("POST", "/apps", fmt.Sprintf(`{"name":"a%d","image":"x","port":8080,"project_id":%d}`, i, p.ID), "Cookie", u).Code
		})
		if got := c.text("SELECT COUNT(*) FROM apps a JOIN projects p ON p.id = a.project_id WHERE a.deleted_at IS NULL AND p.deleted_at IS NOT NULL"); got != "0" {
			t.Fatalf("round %d: %s apps in deleted projects", i, got)
		}
		c.exec("UPDATE apps SET deleted_at = '2026-01-01 00:00:00'")
	}
}

// What is wrong with a body is told without repeating all of it.
func TestLongInvalidBodies(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	fields := func(n int) string {
		var b strings.Builder
		b.WriteString(`{"name":5`)
		for i := range n {
			fmt.Fprintf(&b, `,"k%d":1`, i)
		}
		return b.String() + "}"
	}
	for n, echo := range map[int]bool{100: true, 300_000: false} {
		w := c.want(422, c.do("POST", "/projects", fields(n), "Cookie", admin))
		var got struct{ Detail []struct{ Input any } }
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Detail) != 20 || (got.Detail[0].Input != nil) != echo || w.Body.Len() > 10_000 {
			t.Errorf("%d fields: %d errors, %d bytes, first %v", n, len(got.Detail), w.Body.Len(), got.Detail[0])
		}
	}
	c.want(413, c.do("PATCH", "/auth/me", fields(10_000), "Cookie", admin)) // open to accounts that nobody approved
}

// Long bodies take turns, and each gives its place back, whatever becomes of it.
func TestLongBodiesTakeTurns(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	pad := strings.Repeat(" ", 70_000)
	got := together(20, func(i int) int {
		return c.do("POST", "/projects", []string{`{"name":5}`, `{"name":"x"`, `{"name":"Team"}`}[i%3]+pad, "Cookie", admin).Code
	})
	if got[201] != 1 || got[422] != 14 || got[409]+got[403] != 5 || len(longBodies) != 0 {
		t.Errorf("%v, %d places taken", got, len(longBodies))
	}
}
