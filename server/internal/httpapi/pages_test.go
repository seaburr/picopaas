package httpapi

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/andybalholm/brotli"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/settings"
)

const apexHost = "picopaas.xyz"

// published serves the repository's own public pages and guides.
func published(t *testing.T) *client {
	c := start(t, nil)
	for dir, at := range map[string]**os.Root{"../../../frontend/public": &c.api.static, "../../../docs": &c.api.Docs} {
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { root.Close() })
		*at = root
	}
	return c
}

func (c *client) setting(key, value string) {
	c.exec("DELETE FROM platform_settings WHERE `key` = ?", key)
	c.exec("INSERT INTO platform_settings (`key`, value, updated_at) VALUES (?, ?, '2026-01-01 00:00:00')", key, value)
	c.api.set = settings.New(c.db, c.api.cfg)
}

func TestPublicPages(t *testing.T) {
	c := published(t)
	c.api.cfg.BlogURL = "https://blog.example.com/?a&b"
	get := func(host, path string) (body string, h http.Header) {
		w := c.want(200, c.do("GET", path, "", "Host", host))
		return w.Body.String(), w.Header()
	}
	c.setting("abuse_contact_email", `x"><b>@example.com`)
	for _, open := range []string{"0", "1"} {
		c.setting("public_pages_indexable", open)
		for _, path := range []string{"/", "/privacy"} {
			body, h := get(apexHost, path)
			if strings.Contains(body, "{{") || strings.Contains(body, "<b>@") {
				t.Errorf("%s: a value is missing or can do harm", path)
			}
			if (h.Get("X-Robots-Tag") == "") != (open == "1") || strings.Contains(body, `content="index, follow"`) != (open == "1") {
				t.Errorf("%s with %s: %q", path, open, h.Get("X-Robots-Tag"))
			}
			if h.Get("Content-Security-Policy") == "" || h.Get("Cache-Control") != "no-cache" {
				t.Error(path, h)
			}
		}
		if body, h := get("platform.picopaas.xyz", "/privacy"); h.Get("X-Robots-Tag") == "" || strings.Contains(body, `content="index, follow"`) {
			t.Error("the platform's own copy may be indexed")
		}
		if body, _ := get("platform.picopaas.xyz", "/robots.txt"); body != blockAllRobots {
			t.Error(body)
		}
	}
	robots, _ := get(apexHost, "/robots.txt")
	if !strings.Contains(robots, "User-agent: GPTBot\n") || !strings.HasSuffix(robots, "\nSitemap: https://picopaas.xyz/sitemap.xml\n") {
		t.Error(robots)
	}
	if body, h := get(apexHost, "/sitemap.xml"); h.Get("Content-Type") != "application/xml; charset=utf-8" || strings.Count(body, "<url>") != 3 || !strings.Contains(body, "a&amp;b/") || !strings.Contains(body, "<lastmod>20") {
		t.Error(h, body)
	}
	if body, _ := get(apexHost, "/llms.txt"); !strings.Contains(body, "384 MiB of memory") || !strings.Contains(body, "[Report abuse](mailto:") {
		t.Error(body)
	}
	c.setting("public_pages_indexable", "0")
	for _, path := range []string{"/sitemap.xml", "/llms.txt"} {
		c.want(301, c.do("GET", path, "", "Host", apexHost))
	}
	c.want(301, c.do("POST", "/", "", "Host", apexHost))

	c.api.static = nil // not built
	c.want(301, c.do("GET", "/", "", "Host", apexHost))
	c.want(404, c.do("GET", "/privacy", ""))
	c.setting("public_pages_indexable", "1")
	if body, _ := get(apexHost, "/sitemap.xml"); !strings.Contains(body, time.Now().UTC().Format(time.DateOnly)) {
		t.Error(body)
	}
}

func TestInScript(t *testing.T) {
	const evil = "x\"</script><b>&\\\n"
	got := inScript(evil)
	if strings.ContainsAny(got, "<>&\n") {
		t.Error(got)
	}
	if back, err := pyjson.UnmarshalText(`"` + got + `"`); err != nil || back != evil {
		t.Error(back, err)
	}
}

func FuzzInScript(f *testing.F) {
	f.Add("x\"</script><b>&\\\n\u2028")
	f.Fuzz(func(t *testing.T, s string) {
		got := inScript(s)
		if strings.ContainsAny(got, "<>&\n\r") {
			t.Errorf("%q", got)
		}
		if back, err := pyjson.UnmarshalText(`"` + got + `"`); utf8.ValidString(s) && (err != nil || back != s) {
			t.Error(back, err)
		}
	})
}

// Nobody gets a compression that their request doesn't name.
func FuzzEncoding(f *testing.F) {
	for _, s := range []string{"gzip, deflate, br", "br;q=0", "BR ; Q=1", "gzip;q=0.001,", ";q=1", "*", "br;q=1;q=0"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header["Accept-Encoding"] = []string{s}
		if how := encoding(r); how != "" && how != "br" && how != "gzip" || !strings.Contains(strings.ToLower(s), how) {
			t.Errorf("%q", how)
		}
	})
}

func TestSecurityTxt(t *testing.T) {
	c := start(t, nil)
	c.want(404, c.do("GET", "/.well-known/security.txt", ""))
	c.setting("abuse_contact_email", "abuse@example.com")
	w := c.want(200, c.do("GET", "/.well-known/security.txt", ""))
	if !strings.HasPrefix(w.Body.String(), "Contact: mailto:abuse@example.com\nExpires: 20") || w.Header().Get("Cache-Control") != "public, max-age=300" {
		t.Error(w.Header(), w.Body)
	}
	if end, err := time.Parse(time.RFC3339, securityExpires); err != nil || time.Until(end) < 30*24*time.Hour {
		t.Error("renew securityExpires", err)
	}
}

// Everyone but an active user gets the answer of an address that doesn't exist.
func TestGuides(t *testing.T) {
	c := published(t)
	admin := c.signup("admin@example.com")
	other := c.signup("two@example.com")
	for _, path := range []string{"/docs-content/start", "/docs-content/user", "/docs-content/api", "/docs-content/cli", "/docs-content/recipes", "/openapi.json", "/docs", "/redoc"} {
		nobody, idle := c.want(404, c.do("GET", path, "")), c.want(404, c.do("GET", path, "", "Cookie", other))
		if want := `{"detail":"Not Found"}`; nobody.Body.String() != want || idle.Body.String() != want {
			t.Error(path, nobody.Body, idle.Body)
		}
		if w := c.want(200, c.do("GET", path, "", "Cookie", admin)); w.Body.Len() < 500 {
			t.Error(path, w.Body)
		}
	}
	c.want(404, c.do("GET", "/docs-content/ADMIN_GUIDE.md", "", "Cookie", admin))
	c.exec("UPDATE users SET status = 'active'")
	c.want(403, c.do("GET", "/admin/docs/admin-guide", "", "Cookie", other))
	c.want(200, c.do("GET", "/admin/docs/admin-guide", "", "Cookie", admin))
	c.api.Docs = nil
	c.want(404, c.do("GET", "/admin/docs/admin-guide", "", "Cookie", admin))
	c.api.Docs, _ = os.OpenRoot(t.TempDir())
	c.want(404, c.do("GET", "/docs-content/start", "", "Cookie", admin))
}

// The description of the API has every route but the administrators' and those that aren't for programs, and no other.
func TestDescription(t *testing.T) {
	v, err := pyjson.Unmarshal(openAPI)
	if err != nil {
		t.Fatal(err)
	}
	paths, _ := v.(pyjson.Obj).Get("paths")
	there := map[string]bool{}
	for _, p := range paths.(pyjson.Obj) {
		for _, m := range p.V.(pyjson.Obj) {
			there[strings.ToUpper(m.K)+" "+p.K] = true
		}
	}
	hidden := regexp.MustCompile(`^\w+ /(admin|root|metrics|docs|openapi|redoc|\.well-known|kaisen/bundles)`)
	for _, r := range routes {
		name := r.method + " " + strings.ReplaceAll(r.path, ":path}", "}")
		if there[name] == hidden.MatchString(name) {
			t.Errorf("%s: described %v", name, there[name])
		}
		delete(there, name)
	}
	delete(there, "GET "+everything)
	delete(there, "GET /{full_path}")
	if len(there) > 0 {
		t.Error("not here:", there)
	}
}

func TestCompression(t *testing.T) {
	c := withFrontend(t)
	dir := t.TempDir()
	long := strings.Repeat("let x = 1;\n", 500)
	for name, data := range map[string]string{"index.html": long, "a.js": long, "small.js": "x", "a.png": long} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.api.static = root
	for _, tc := range []struct{ path, accept, encoding, how string }{
		{"/static/a.js", "", "gzip, deflate, br", "br"}, {"/static/a.js", "", "gzip, br;q=0", "gzip"}, {"/static/a.js", "", "br ; q=0.1", "br"}, {"/static/a.js", "", "br;q=.", ""},
		{"/static/a.js", "", "", ""}, {"/static/a.js", "", "brotli", ""}, {"/static/small.js", "", "br", ""}, {"/static/a.png", "", "gzip, br", ""},
		{"/login", "text/html", "br", "br"}, {"/login", "", "br", ""}, // only for a page
		{"/openapi.json", "", "br", ""},
	} {
		w := c.do("GET", tc.path, "", "Accept", tc.accept, "Accept-Encoding", tc.encoding)
		var r io.Reader = w.Body
		switch tc.how {
		case "br":
			r = brotli.NewReader(w.Body)
		case "gzip":
			if r, err = gzip.NewReader(w.Body); err != nil {
				t.Fatal(err)
			}
		}
		got, err := io.ReadAll(r)
		if how := w.Header().Get("Content-Encoding"); err != nil || how != tc.how || w.Code == 200 && len(got) != len(long) && len(got) != 1 {
			t.Errorf("%+v: %q %d bytes %v", tc, how, len(got), err)
		}
		if tc.how != "" && !strings.HasSuffix(w.Header().Get("Vary"), "Accept-Encoding") {
			t.Errorf("%+v: %v", tc, w.Header())
		}
	}
	// a part of a file is of the file itself
	if w := c.want(206, c.do("GET", "/static/a.js", "", "Accept-Encoding", "br", "Range", "bytes=0-2")); w.Body.String() != "let" || w.Header().Get("Content-Encoding") != "" {
		t.Error(w.Header(), w.Body)
	}
	tag := c.do("GET", "/static/a.js", "").Header().Get("ETag")
	c.want(304, c.do("GET", "/static/a.js", "", "Accept-Encoding", "br", "If-None-Match", tag))
}

func TestPackCache(t *testing.T) {
	var c packCache
	one := bytes.Repeat([]byte("x"), 5000)
	first := c.pack("br", one)
	if &first[0] != &c.pack("br", one)[0] {
		t.Error("compressed twice")
	}
	if c.pack("gzip", one)[0] != 0x1f || c.used.Len() != 2 {
		t.Error("the two ways are mixed up")
	}
	for i := range 100 {
		c.pack("br", append(bytes.Repeat([]byte("y"), 2000), byte(i)))
		c.pack("br", one)
	}
	if c.used.Len() != packedFiles || len(c.all) != packedFiles || &first[0] != &c.pack("br", one)[0] {
		t.Error(c.used.Len(), "files are kept, and what is used all the time goes")
	}
	c.size += packedBytes // as if they were big
	c.pack("br", []byte("z"))
	if c.size > packedBytes || c.used.Len() != 0 {
		t.Error(c.size, c.used.Len())
	}
}

func TestMetrics(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	other := c.signup("two@example.com")
	c.exec("UPDATE users SET status = 'active'")
	c.exec("INSERT INTO users (id, email, password_hash, `role`, status, app_limit, created_at) VALUES (9, 'x@example.com', 'x', 'user', 'rejected', 5, '2026-01-01 00:00:00')")
	c.exec("INSERT INTO db_servers (id, name, host, port, admin_user, admin_password_encrypted, engine, max_databases, status, created_at) VALUES (8, 'a', 'h', 1, 'u', 'x', 'mysql', 5, 'active', '2026-01-01 00:00:00'), (9, 'b', 'h', 1, 'u', 'x', 'pg', 5, 'active', '2026-01-01 00:00:00')")
	for i, gone := range []any{nil, nil, "2026-01-01 00:00:00"} {
		c.exec("INSERT INTO apps (id, owner_id, name, hostname, image, port, want_db, want_storage, status, volume_size_gi, created_at, deleted_at) VALUES (?, 1, 'a', ?, 'x', 80, FALSE, FALSE, 'running', ?, '2026-01-01 00:00:00', ?)", 70+i, fmt.Sprint("h", i), map[bool]any{true: 1, false: nil}[i != 0], gone)
	}
	_, key := c.key(admin, "{}")
	for _, h := range [][]string{nil, {"Cookie", other}, {"Authorization", "Bearer " + key}, {"Authorization", "Bearer "}, {"Authorization", "Bearer not-the-token"}} {
		if w := c.want(404, c.do("GET", "/metrics", "", h...)); w.Body.String() != `{"detail":"Not found."}` {
			t.Error(w.Body)
		}
	}
	c.api.cfg.MetricsToken, c.api.cfg.MaxNodes = "not-the-token", int64(4)
	c.api.work.Cluster(t.Context())
	c.do("GET", "/nope", "")
	c.do("PROPFIND", "/apps/5", "")
	for _, h := range [][]string{{"Cookie", admin}, {"Authorization", "Bearer not-the-token"}} {
		w := c.want(200, c.do("GET", "/metrics", "", h...))
		for _, want := range []string{"\npicopaas_users 2.0\n", "\npicopaas_apps 2.0\n", "\npicopaas_volumes 1.0\n", `{type="mysql"} 1.0`, `{type="psql"} 1.0`, "\npicopaas_cluster_nodes_max 4.0\n", "\npicopaas_http_requests_in_flight 0.0\n",
			`{method="POST",path="/auth/register",status="201"} 2.0`, `{method="GET",path="/{full_path:path}",status="404"} 1.0`, `{method="OTHER",path="/apps/{app_id}",status="405"} 1.0`} {
			if !strings.Contains(w.Body.String(), want) {
				t.Errorf("no %q in %s", want, w.Body)
			}
		}
		if strings.Contains(w.Body.String(), `path="/metrics"`) || w.Header().Get("Cache-Control") != "no-store" {
			t.Error(w.Header(), w.Body)
		}
	}
	c.want(404, c.do("GET", "/metrics", "", "Authorization", "Bearer x"))
}
