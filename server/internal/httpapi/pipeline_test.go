package httpapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func withFrontend(t *testing.T) *client {
	t.Helper()
	c := start(t, map[string]string{"LEGACY_HOSTS": "Old.example.com, other.example.com"})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	static := filepath.Join(dir, "static")
	for name, body := range map[string]string{"index.html": "<title>app</title>", "404.html": "custom 404", "suspended.html": "custom 503",
		"icon-32.png": "png", "assets/a.js": "js", "odd.xyz": "x"} {
		p := filepath.Join(static, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "outside.txt"), filepath.Join(static, "link.txt")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(static)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	c.api.static = root
	return c
}

func TestFrontendFiles(t *testing.T) {
	c := withFrontend(t)
	for _, tc := range []struct {
		method, path, body, cache string
		status                    int
		headers                   []string
	}{
		{"GET", "/static/assets/a.js", "js", "public, max-age=31536000, immutable", 200, nil},
		{"GET", "/static/icon-32.png", "png", "public, max-age=3600", 200, nil},
		{"HEAD", "/static/icon-32.png", "", "public, max-age=3600", 200, nil},
		{"GET", "/static/odd.xyz", "x", "public, max-age=3600", 200, nil},
		{"GET", "/static/nope.js", `{"detail":"Not Found"}`, "no-store", 404, nil},
		{"GET", "/static/assets", `{"detail":"Not Found"}`, "no-store", 404, nil},
		{"GET", "/static/link.txt", `{"detail":"Not Found"}`, "no-store", 404, nil}, // a link out of the directory
		{"GET", "/static/../outside.txt", `{"detail":"Not Found"}`, "no-store", 404, nil},
		{"GET", "/static/%2e%2e/outside.txt", `{"detail":"Not Found"}`, "no-store", 404, nil},
		{"POST", "/static/icon-32.png", `{"detail":"Method Not Allowed"}`, "no-store", 405, nil},
		{"GET", "/dashboard", "<title>app</title>", "no-cache", 200, nil},
		{"GET", "/auth/me", "<title>app</title>", "no-cache", 200, []string{"Accept", "text/html"}},
		{"GET", "/auth/me", "<title>app</title>", "no-cache", 200, []string{"Accept", "*/*", "Sec-Fetch-Mode", "navigate"}},
	} {
		w := c.want(tc.status, c.do(tc.method, tc.path, "", tc.headers...))
		if w.Body.String() != tc.body || w.Header().Get("Cache-Control") != tc.cache {
			t.Errorf("%s %s: %q, cache %q", tc.method, tc.path, w.Body, w.Header().Get("Cache-Control"))
		}
	}
	for _, h := range [][]string{{"Accept", "application/json, text/html"}, {"Accept", "application/problem+json"}, {"Accept", "text/html", "Sec-Fetch-Mode", "cors"}} {
		c.want(401, c.do("GET", "/auth/me", "", h...)) // API clients never get the page
	}
	c.want(200, c.do("GET", "/healthz", "", "Accept", "text/html"))
	tag := c.do("GET", "/static/icon-32.png", "").Header().Get("ETag")
	c.want(304, c.do("GET", "/static/icon-32.png", "", "If-None-Match", tag))
}

func TestHosts(t *testing.T) {
	c := withFrontend(t)
	host := func(h, method, path string) (int, string, string) {
		w := c.do(method, path, "", "Host", h)
		return w.Code, w.Body.String(), w.Header().Get("Location")
	}
	for _, tc := range []struct {
		host, method, path string
		status             int
		body, location     string
	}{
		{"old.example.com", "GET", "/apps/1?a=b&c=%2F", 301, "", "https://platform.picopaas.xyz/apps/1?a=b&c=%2F"},
		{"other.example.com:443", "POST", "/auth/login", 301, "", "https://platform.picopaas.xyz/auth/login"},
		{"picopaas.xyz", "GET", "/login", 301, "", "https://platform.picopaas.xyz/login"},
		{"picopaas.xyz", "GET", "//evil.example/x", 301, "", "https://platform.picopaas.xyz//evil.example/x"},
		{"nothing.picopaas.xyz", "GET", "/", 404, "custom 404", ""},
		{"nothing.picopaas.xyz", "POST", "/auth/login", 404, "custom 404", ""}, // the API isn't served on tenant hosts
		{"nothing.picopaas.xyz", "GET", "/auth/me", 404, "custom 404", ""},
		{"nothing.picopaas.xyz", "GET", "/static/icon-32.png", 200, "png", ""},
		{"platform.picopaas.xyz", "GET", "/healthz", 200, `{"status":"ok"}`, ""},
	} {
		code, body, loc := host(tc.host, tc.method, tc.path)
		if code != tc.status || body != tc.body || loc != tc.location {
			t.Errorf("%s %s%s: %d %q %q", tc.method, tc.host, tc.path, code, body, loc)
		}
	}

	c.signup("admin@example.com")
	c.exec(`INSERT INTO apps (owner_id, name, hostname, image, port, want_db, want_storage, status, created_at)
		VALUES (1, 'a', 'sleepy', 'x', 80, FALSE, FALSE, 'suspended', '2026-01-01')`)
	if code, body, _ := host("sleepy.picopaas.xyz", "GET", "/"); code != 503 || body != "custom 503" {
		t.Errorf("suspended app: %d %q", code, body)
	}
	c.exec("UPDATE apps SET status = 'running'")
	if code, _, _ := host("sleepy.picopaas.xyz", "GET", "/"); code != 503 {
		t.Errorf("the answer isn't cached: %d", code)
	}
	c.api.suspended["sleepy.picopaas.xyz"] = hostState{time.Now().Add(-time.Minute), true}
	if code, _, _ := host("sleepy.picopaas.xyz", "GET", "/"); code != 404 {
		t.Errorf("the cached answer never expires: %d", code)
	}
	for i := range 1100 { // made-up names must not grow the cache without bound
		c.api.suspended[strings.Repeat("x", i)] = hostState{}
	}
	host("another.picopaas.xyz", "GET", "/")
	if n := len(c.api.suspended); n > 1001 {
		t.Errorf("%d cached hosts", n)
	}
}

func TestWithoutAFrontend(t *testing.T) {
	c := start(t, nil)
	c.want(404, c.do("GET", "/dashboard", ""))
	if w := c.want(404, c.do("GET", "/", "", "Host", "gone.picopaas.xyz")); !strings.Contains(w.Body.String(), "No app lives at this address") {
		t.Error(w.Body)
	}
	c.signup("admin@example.com")
	c.exec(`INSERT INTO apps (owner_id, name, hostname, image, port, want_db, want_storage, status, created_at)
		VALUES (1, 'a', 'sleepy', 'x', 80, FALSE, FALSE, 'suspended', '2026-01-01')`)
	if w := c.want(503, c.do("GET", "/", "", "Host", "sleepy.picopaas.xyz")); !strings.Contains(w.Body.String(), "suspended") {
		t.Error(w.Body)
	}
}
