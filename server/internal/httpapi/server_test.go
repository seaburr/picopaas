package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/servicetest"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

type ref struct {
	Method, Path string
	Guards       []string
	Status       int
}

func reference(t *testing.T) []ref {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []ref
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// added are the routes that the Python server never had: since 2027 only this one gets new features.
var added = []string{"GET /apps/{app_id}/registry-logins", "PUT /apps/{app_id}/registry-login", "DELETE /apps/{app_id}/registry-logins/{host}"}

// Every other route must exist in the Python server, behind the same guards.
func TestRoutesMatchReference(t *testing.T) {
	want := map[string][]string{}
	for _, r := range reference(t) {
		want[r.Method+" "+r.Path] = r.Guards
	}
	expands := map[guard][]string{
		public:        {},
		currentUser:   {"get_current_user"},
		activeUser:    {"get_active_user", "get_current_user"},
		sessionAuth:   {"get_active_user", "get_current_user", "require_session_auth"},
		sessionUser:   {"get_active_user", "get_current_user", "require_session_user"},
		platformAdmin: {"get_current_user", "require_platform_admin"},
		adminSession:  {"get_current_user", "require_admin_session", "require_platform_admin"},
		adminAction:   {"get_current_user", "require_admin_action", "require_platform_admin"},
		adminStop:     {"get_current_user", "require_admin_stop", "require_platform_admin"},
		rootKey:       {"_require_root_key"},
		kaisenUser:    {"get_active_user", "get_current_user", "require_kaisen"},
		kaisenOpen:    {"require_kaisen"},
	}
	for _, r := range routes {
		if slices.Contains(added, r.method+" "+r.path) {
			continue
		}
		guards, ok := want[r.method+" "+r.path]
		if !ok {
			t.Errorf("%s %s is not in the reference server", r.method, r.path)
			continue
		}
		slices.Sort(guards)
		if !slices.Equal(guards, expands[r.guard]) {
			t.Errorf("%s %s: guards %v, reference has %v", r.method, r.path, expands[r.guard], guards)
		}
	}
	t.Logf("ported %d of %d routes", len(routes), len(want))
}

func TestSettingsMatchReference(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]struct{ Default any }
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	got := settings.Defaults(c)
	for k, w := range want {
		g := got[k]
		if n, ok := g.(int); ok {
			g = float64(n)
		}
		if !reflect.DeepEqual(g, w.Default) {
			t.Errorf("%s = %v, reference has %v", k, g, w.Default)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d settings, reference has %d", len(got), len(want))
	}
}

type client struct {
	t        testing.TB
	api      *Server
	db       *store.DB
	services *servicetest.Services
	cluster  *kubetest.Server
	outside  *servicetest.Outside // GitHub and the model
}

// connect makes the server that c asks, with stand-ins for everything around it.
func (c *client) connect(cfg *config.Config, db *store.DB) {
	c.t.Helper()
	box, err := fernet.New(cfg.FernetKey)
	if err != nil {
		c.t.Fatal(err)
	}
	d := reconciler.Deps{Kube: kube.New(c.cluster.URL), Databases: c.services.Databases, Objects: c.services.Store(), Images: knownImages, Notify: c.services.Notify(), Runner: c.services.Backups(cfg)}
	if c.api, err = New(cfg, db, nil, reconciler.New(cfg, db, box, d), Outside{Cluster: d.Kube, Images: c.services, GitHub: kaisen.GitHubAPI(c.cluster.URL + "/github"), Model: kaisen.Anthropic{Config: cfg, Base: c.cluster.URL + "/model"}, Later: func(job func()) { job() }}); err != nil {
		c.t.Fatal(err)
	}
	c.api.dns, c.db = fakeDNS{}, db
}

func start(t testing.TB, env map[string]string) *client {
	t.Helper()
	dbURL := storetest.New(t)
	cfg, err := config.Load(func(k string) string {
		if k == "DATABASE_URL" {
			return dbURL
		}
		return env[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := &client{t: t}
	if c.services, err = servicetest.Load("../../parity/services.json"); err != nil {
		t.Fatal(err)
	}
	c.cluster = c.services.Cluster()
	c.outside = servicetest.NewOutside()
	mux := http.NewServeMux()
	mux.Handle("/", c.cluster)
	mux.Handle("/github/", c.outside)
	mux.Handle("/model/", c.outside)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c.cluster.URL = srv.URL
	c.connect(cfg, db)
	return c
}

func (c *client) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	// a request that waits for itself, such as for a second connection inside a transaction, must not hang the tests
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, method, "http://localhost"+path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(headers); i += 2 {
		if headers[i] == "Host" {
			r.Host = headers[i+1]
			continue
		}
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	c.api.ServeHTTP(w, r)
	return w
}

func (c *client) want(status int, w *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	c.t.Helper()
	if w.Code != status {
		c.t.Fatalf("status %d, want %d: %s", w.Code, status, w.Body)
	}
	return w
}

func (c *client) signup(email string) string {
	c.t.Helper()
	w := c.want(201, c.do("POST", "/auth/register", `{"email":"`+email+`","password":"not-the-password","accept_terms":true}`))
	return strings.Split(w.Header().Get("Set-Cookie"), ";")[0]
}

// How much is read depends on who sends it (K258).
func TestLongBodies(t *testing.T) {
	c := start(t, nil)
	mine := c.signup("a@example.com")
	pad := func(n int) string { return "{}" + strings.Repeat(" ", n-2) }
	for _, x := range []struct {
		path   string
		size   int
		cookie string
		want   int
	}{
		{"/auth/login", openBody, "", 422}, {"/auth/login", openBody + 1, "", 413}, {"/auth/login", openBody + 1, mine, 413}, {"/root/admin-reset", openBody + 1, "", 404},
		{"/apps", openBody, "", 401}, {"/apps", mostBody + 1, "", 401}, {"/apps", mostBody, mine, 422}, {"/apps", mostBody + 1, mine, 413},
	} {
		if w := c.do("POST", x.path, pad(x.size), "Cookie", x.cookie); w.Code != x.want {
			t.Errorf("%d bytes to %s: %d, want %d: %s", x.size, x.path, w.Code, x.want, w.Body)
		}
	}
	// without a Content-Length
	r := httptest.NewRequest("POST", "http://localhost/apps", struct{ io.Reader }{strings.NewReader(pad(mostBody + 1))})
	r.Header.Set("Cookie", mine)
	w := httptest.NewRecorder()
	c.api.ServeHTTP(w, r)
	c.want(413, w)
}

func (c *client) exec(q string, args ...any) {
	c.t.Helper()
	if _, err := c.db.RawForTests().Exec(q, args...); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) key(cookie, body string) (id, key string) {
	c.t.Helper()
	var k struct {
		ID  json.Number
		Key string
	}
	w := c.want(201, c.do("POST", "/api/keys", body, "Cookie", cookie))
	if err := json.Unmarshal(w.Body.Bytes(), &k); err != nil {
		c.t.Fatal(err)
	}
	return k.ID.String(), k.Key
}

func TestAccountGuards(t *testing.T) {
	c := start(t, nil)
	admin, pending := c.signup("admin@example.com"), c.signup("second@example.com")
	c.want(200, c.do("GET", "/api/keys", "", "Cookie", admin))
	c.want(200, c.do("GET", "/auth/me", "", "Cookie", pending))
	c.want(403, c.do("GET", "/api/keys", "", "Cookie", pending))
	c.want(401, c.do("GET", "/auth/me", ""))
	for status, code := range map[string]int{"suspended": 200, "rejected": 401, "deleted": 401} {
		c.exec("UPDATE users SET status = ? WHERE id = 2", status)
		c.want(code, c.do("GET", "/auth/me", "", "Cookie", pending))
		if w := c.do("GET", "/api/keys", "", "Cookie", pending); w.Code < 400 {
			t.Errorf("a %s account reached an active-user route", status)
		}
	}
}

func TestAPIKeys(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	id, full := c.key(admin, "")
	_, read := c.key(admin, `{"scope":"read"}`)
	c.want(200, c.do("GET", "/api/keys", "", "Authorization", "Bearer "+full))
	c.want(403, c.do("POST", "/api/keys", "{}", "Authorization", "Bearer "+full)) // a key can't mint keys
	c.want(403, c.do("DELETE", "/api/keys/"+id, "", "Authorization", "Bearer "+full))
	c.want(200, c.do("GET", "/auth/me", "", "Authorization", "Bearer "+read))
	c.want(403, c.do("PATCH", "/auth/me", "{}", "Authorization", "Bearer "+read))

	c.exec("UPDATE api_keys SET disabled_at = ? WHERE id = ?", store.Now(), id)
	if w := c.want(401, c.do("GET", "/auth/me", "", "Authorization", "Bearer "+full)); !strings.Contains(w.Body.String(), "disabled by a platform admin") {
		t.Error("a disabled key's refusal doesn't say so")
	}
	c.exec("UPDATE api_keys SET disabled_at = NULL")
	c.want(204, c.do("DELETE", "/api/keys/"+id, "", "Cookie", admin))
	c.want(401, c.do("GET", "/auth/me", "", "Authorization", "Bearer "+full))

	var stored string
	if err := c.db.RawForTests().QueryRow("SELECT hashed FROM api_keys WHERE id = ?", id).Scan(&stored); err != nil || stored != security.HashAPIKey(full) {
		t.Error("the stored key is not its hash")
	}
	// Another user's key looks like one that doesn't exist.
	other := c.signup("second@example.com")
	c.exec("UPDATE users SET status = 'active'")
	otherID, _ := c.key(other, "")
	c.want(404, c.do("DELETE", "/api/keys/"+otherID, "", "Cookie", admin))
}

func TestCrossSiteWrites(t *testing.T) {
	c := start(t, nil)
	admin := c.signup("admin@example.com")
	patch := func(h ...string) int {
		return c.do("PATCH", "/auth/me", "{}", append([]string{"Cookie", admin}, h...)...).Code
	}
	for _, h := range [][]string{{"Origin", "https://evil.example"}, {"Origin", "null"}, {"Origin", "http://app.localhost"},
		{"Sec-Fetch-Site", "same-site"}, {"Sec-Fetch-Site", "cross-site"}} {
		if got := patch(h...); got != 403 {
			t.Errorf("%v: status %d", h, got)
		}
	}
	for _, h := range [][]string{nil, {"Origin", "http://localhost"}, {"Sec-Fetch-Site", "same-origin"}} {
		if got := patch(h...); got != 200 {
			t.Errorf("%v: status %d", h, got)
		}
	}
}

func TestThrottles(t *testing.T) {
	c := start(t, map[string]string{"API_KEY_RATE_PER_MINUTE": "3", "INVALID_API_KEY_IP_MAX_PER_MINUTE": "2", "REGISTER_IP_MAX": "3"})
	admin := c.signup("admin@example.com")
	_, key := c.key(admin, "")
	for range 3 {
		c.want(200, c.do("GET", "/auth/me", "", "Authorization", "Bearer "+key))
	}
	for range 2 {
		if w := c.want(429, c.do("GET", "/auth/me", "", "Authorization", "Bearer "+key)); w.Header().Get("Retry-After") == "" {
			t.Error("no Retry-After")
		}
	}
	var audits int
	if err := c.db.RawForTests().QueryRow("SELECT COUNT(*) FROM audit_log WHERE action = 'api_key.rate_limited'").Scan(&audits); err != nil || audits != 1 {
		t.Errorf("%d audit rows for one refused window, %v", audits, err)
	}

	// The proxy's own X-Forwarded-For entry counts; what the client wrote before it doesn't buy a fresh allowance.
	bad := func(xff string) int {
		return c.do("GET", "/auth/me", "", "Authorization", "Bearer nope", "X-Forwarded-For", xff).Code
	}
	if a, b, d, e := bad("1.1.1.1, 9.9.9.9"), bad("2.2.2.2, 9.9.9.9"), bad("3.3.3.3, 9.9.9.9"), bad("8.8.8.8"); a != 401 || b != 401 || d != 429 || e != 401 {
		t.Errorf("invalid keys: %d %d %d, other address %d", a, b, d, e)
	}

	login := func(pw string) int {
		return c.do("POST", "/auth/login", `{"email":"admin@example.com","password":"`+pw+`"}`).Code
	}
	for range config.LoginEmailMaxFails {
		if got := login("wrong-one"); got != 401 {
			t.Fatalf("status %d", got)
		}
	}
	if got := login("not-the-password"); got != 429 {
		t.Errorf("locked account: status %d", got)
	}
	c.exec("UPDATE auth_throttle SET window_start = ?", store.At(time.Now().Add(-2*time.Hour)))
	if got := login("not-the-password"); got != 200 {
		t.Errorf("after the window: status %d", got)
	}
}

func TestOnlyOneFirstAdmin(t *testing.T) {
	c := start(t, nil)
	c.exec("INSERT INTO platform_init (id) VALUES (1)") // another signup got there first
	c.signup("late@example.com")
	u, err := c.db.UserByEmail(context.Background(), "late@example.com")
	if err != nil || u.Admin() || u.Status != "pending" {
		t.Errorf("%+v, %v", u, err)
	}
}

func TestProductionCookie(t *testing.T) {
	c := start(t, nil)
	c.api.cfg.Dev = false
	w := c.do("POST", "/auth/register", `{"email":"a@example.com","password":"not-the-password","accept_terms":true}`)
	got := w.Header().Get("Set-Cookie")
	if !strings.HasPrefix(got, "__Host-session=") || !strings.Contains(got, "; Secure") || !strings.Contains(got, "; HttpOnly") {
		t.Errorf("cookie: %s", strings.SplitN(got, "=", 2)[0])
	}
}

func TestPanicIsA500(t *testing.T) {
	c := start(t, nil)
	c.api.db = nil
	if w := c.do("GET", "/auth/me", "", "Authorization", "Bearer x"); w.Code != http.StatusInternalServerError || w.Body.String() != "Internal Server Error" {
		t.Errorf("%d %q", w.Code, w.Body)
	}
}
