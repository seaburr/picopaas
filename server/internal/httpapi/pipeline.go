package httpapi

import (
	"cmp"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
)

// ServeHTTP runs the pipeline of spec section 5, outermost first: headers and robots.txt, CSRF guard, host routing,
// the SPA on browser navigations, then the routes.
func (s *Server) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w := &headerWriter{ResponseWriter: rw, s: s, path: r.URL.Path}
	host, _, _ := strings.Cut(r.Host, ":")
	host = strings.ToLower(host)
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	robots := r.URL.Path == "/robots.txt" && read
	if r.URL.Path != "/metrics" && !robots {
		end := s.requests.Begin(r.Method)
		defer func() { end(w.route, cmp.Or(w.status, 500)) }()
	}
	defer func() { // the path only: a query string can hold a token
		fmt.Printf("%s INFO    access %s \"%s %s %s\" %d\n", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
			r.RemoteAddr, r.Method, forLog(r.URL), r.Proto, w.status)
	}()
	defer recovered(w)
	if robots {
		s.robotsFile(w, r, host)
		return
	}
	if r.Method == http.MethodGet && (strings.HasPrefix(r.URL.Path, "/static/") || navigation(r)) {
		c := &compressor{ResponseWriter: w, how: encoding(r), cache: &s.packs}
		s.answer(c, r, host, read)
		c.finish()
		return
	}
	s.answer(w, r, host, read)
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request, host string, read bool) {
	if s.crossSite(r) {
		s.writeError(w, &Error{Status: 403, Detail: "Cross-site request blocked."})
		return
	}
	if s.routeHost(w, r, host, read) {
		return
	}
	if read && s.static != nil && !passthrough(r.URL.Path) && navigation(r) && s.file(w, r, "index.html", 200, "no-cache") {
		return
	}
	s.dispatch(w, r)
}

// Tokens in a path let whoever has them in, so they don't belong in a log.
var tokenPath = regexp.MustCompile(`(/invites/|/kaisen/bundles/|/hooks/deploy/)[^/]+`)

// forLog looks at the decoded path: that is what finds the route, however a client wrote it.
func forLog(u *url.URL) string {
	if !tokenPath.MatchString(u.Path) {
		return u.EscapedPath()
	}
	return (&url.URL{Path: tokenPath.ReplaceAllString(u.Path, "${1}redacted")}).EscapedPath()
}

func text(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func page(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// headerWriter adds the headers every response carries, just before they are sent.
type headerWriter struct {
	http.ResponseWriter
	s      *Server
	path   string
	sent   bool
	status int

	indexable bool   // search engines may have it
	route     string // the pattern of the route that took the request
}

func inner(w http.ResponseWriter) *headerWriter {
	if c, ok := w.(*compressor); ok {
		w = c.ResponseWriter
	}
	h, _ := w.(*headerWriter)
	return h
}

// taken notes the route for the metrics.
func taken(w http.ResponseWriter, route string) {
	if h := inner(w); h != nil {
		h.route = route
	}
}

func (w *headerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *headerWriter) Write(b []byte) (int, error) {
	if !w.sent {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(b)
}

func (w *headerWriter) WriteHeader(status int) {
	if w.sent {
		return
	}
	w.sent, w.status = true, status
	h := w.Header()
	if !w.indexable {
		h.Set("X-Robots-Tag", "noindex, nofollow")
	}
	h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	if w.path != "/docs" && w.path != "/redoc" && h.Get("Content-Security-Policy") == "" {
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https://"+
			w.s.cfg.PlatformHost+"; font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'")
	}
	if strings.HasPrefix(h.Get("Content-Type"), "application/json") {
		// Per-user and live, and the same URL can serve the SPA: never cache unless the route set its own policy.
		if h.Get("Cache-Control") == "" {
			h.Set("Cache-Control", "no-store")
		}
		vary := "Sec-Fetch-Mode, Accept"
		if own := h.Get("Vary"); own != "" {
			vary = own + ", " + vary
		}
		h.Set("Vary", vary)
	}
	w.ResponseWriter.WriteHeader(status)
}

func safeMethod(m string) bool { return m == "GET" || m == "HEAD" || m == "OPTIONS" }

// crossSite is the CSRF guard. Tenant apps are subdomains of the platform's own site, so SameSite=Lax cookies still come
// along on their requests; a write that authenticates by cookie must come from the platform's own origin.
func (s *Server) crossSite(r *http.Request) bool {
	if safeMethod(r.Method) || cookie(r, s.cfg.CookieName()) == "" || r.Header.Get("Authorization") != "" {
		return false
	}
	if o, ok := r.Header["Origin"]; ok {
		u, err := url.Parse(o[0])
		if err != nil {
			return true
		}
		host := u.Host
		if u.User != nil { // Python compares the whole netloc
			host = u.User.String() + "@" + host
		}
		return !strings.EqualFold(host, r.Host)
	}
	site, ok := r.Header["Sec-Fetch-Site"]
	return ok && site[0] != "same-origin" && site[0] != "none"
}

const (
	fallback404       = "<!doctype html><title>Not found</title><h1>404</h1><p>No app lives at this address.</p>"
	fallbackSuspended = "<!doctype html><title>Suspended</title><h1>503</h1><p>This app is suspended.</p>"
)

// routeHost answers requests that aren't for the platform host. It reports whether it did.
func (s *Server) routeHost(w http.ResponseWriter, r *http.Request, host string, read bool) bool {
	c := s.cfg
	toPlatform := func() bool {
		u := "https://" + c.PlatformHost + (&url.URL{Path: r.URL.Path}).EscapedPath()
		if r.URL.RawQuery != "" {
			u += "?" + r.URL.RawQuery
		}
		w.Header().Set("Location", u)
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusMovedPermanently)
		return true
	}
	switch {
	case slices.Contains(c.LegacyHosts, host):
		return toPlatform()
	case strings.HasSuffix(host, "."+strings.ToLower(c.AppDomain)) && host != c.PlatformHost && host != c.ApexHost:
		// An app with an Ingress never reaches this service, so this one is suspended or doesn't exist.
		switch r.URL.Path {
		case "/static/icon-32.png", "/static/icon-64.png", "/static/icon-180.png": // the logo on these pages
			if read && s.file(w, r, strings.TrimPrefix(r.URL.Path, "/static/"), 200, "public, max-age=86400") {
				return true
			}
		}
		if s.isSuspended(r, host) {
			if !s.file(w, r, "suspended.html", 503, "no-store") {
				w.Header().Set("Cache-Control", "no-store")
				page(w, 503, fallbackSuspended)
			}
		} else if !s.file(w, r, "404.html", 404, "no-store") {
			w.Header().Set("Cache-Control", "no-store")
			page(w, 404, fallback404)
		}
		return true
	case host == c.ApexHost:
		if strings.HasPrefix(r.URL.Path, "/static/") || strings.HasPrefix(r.URL.Path, "/healthz") {
			return false
		}
		return read && s.apexPage(w, r) || toPlatform()
	case host == c.PlatformHost && r.URL.Path == "/privacy" && read:
		return s.page(w, r, "privacy.html", false)
	}
	return false
}

// isSuspended is cached for about 10 s: a suspended app's visitors must not become a query each.
func (s *Server) isSuspended(r *http.Request, host string) bool {
	if len(host) > 253 { // no name of a host
		return false
	}
	s.mu.Lock()
	hit, ok := s.suspended[host]
	s.mu.Unlock()
	if ok && time.Since(hit.at) < 10*time.Second {
		return hit.suspended
	}
	yes, err := s.db.HostSuspended(r.Context(), strings.TrimSuffix(host, "."+strings.ToLower(s.cfg.AppDomain)))
	if err != nil {
		slog.Warn("suspended-host lookup failed", "err", err)
		yes = false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.suspended) > 1000 {
		clear(s.suspended)
	}
	s.suspended[host] = hostState{time.Now(), yes}
	return yes
}

// passthrough lists paths a browser may open that must not be swapped for the SPA.
func passthrough(p string) bool {
	for _, x := range []string{"/.well-known/", "/kaisen/bundles/", "/static/", "/healthz", "/metrics", "/docs", "/redoc", "/openapi.json"} {
		if strings.HasPrefix(p, x) {
			return true
		}
	}
	return false
}

// navigation tells a page load from the SPA's own fetch calls and from API clients.
func navigation(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	first, _, _ := strings.Cut(accept, ",")
	first, _, _ = strings.Cut(first, ";")
	if first = strings.ToLower(strings.TrimSpace(first)); first == "application/json" || strings.HasSuffix(first, "+json") {
		return false
	}
	if mode, ok := r.Header["Sec-Fetch-Mode"]; ok {
		return mode[0] == "navigate"
	}
	return strings.HasPrefix(accept, "text/html")
}

// fallback is the catch-all: a 404 for API-looking paths, the SPA for everything else.
func (s *Server) fallback(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	for _, x := range []string{"auth", "apps", "projects", "invites", "admin", "kaisen", "api", "healthz", "metrics", "static"} {
		if strings.HasPrefix(p, x) {
			s.writeError(w, fail(404, "That API path doesn't exist. Check the URL against the API docs at /guide/api."))
			return
		}
	}
	if !s.file(w, r, "index.html", 200, "no-cache") {
		s.writeError(w, fail(404, "frontend not built: run `npm run build` in frontend/"))
	}
}

var types = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8",
	".txt": "text/plain; charset=utf-8", ".json": "application/json", ".map": "application/json", ".svg": "image/svg+xml",
	".png": "image/png", ".ico": "image/vnd.microsoft.icon", ".woff2": "font/woff2", ".webmanifest": "application/manifest+json",
}

// file sends one file of the built frontend; it reports false when there is none. The root confines the path.
func (s *Server) file(w http.ResponseWriter, r *http.Request, name string, status int, cache string) bool {
	if s.static == nil {
		return false
	}
	f, err := s.static.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	ctype := types[path.Ext(name)]
	if ctype == "" {
		if ctype = mime.TypeByExtension(path.Ext(name)); ctype == "" {
			ctype = "text/plain; charset=utf-8"
		}
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	if cache != "" {
		h.Set("Cache-Control", cache)
	}
	if name == "index.html" && cache == "no-cache" { // the app itself: the same address also has JSON
		h.Set("Vary", "Sec-Fetch-Mode, Accept")
	}
	h.Set("ETag", `"`+strconv.FormatInt(st.ModTime().UnixNano(), 36)+"-"+strconv.FormatInt(st.Size(), 36)+`"`)
	if status == 200 {
		http.ServeContent(w, r, "", st.ModTime(), f)
		return true
	}
	h.Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, f)
	}
	return true
}

func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.writeError(w, &Error{Status: 405, Detail: "Method Not Allowed", Header: map[string]string{"Allow": "GET, HEAD"}})
		return
	}
	cache := "public, max-age=" + strconv.Itoa(config.StaticOtherMaxAge)
	if strings.HasPrefix(r.URL.Path, "/static/assets/") { // content-hashed names
		cache = "public, max-age=" + strconv.Itoa(config.StaticAssetMaxAge) + ", immutable"
	}
	if !s.file(w, r, strings.TrimPrefix(r.URL.Path, "/static/"), 200, cache) {
		s.writeError(w, fail(404, "Not Found"))
	}
}
