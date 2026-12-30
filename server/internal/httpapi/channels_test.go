package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/notify"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

// TestChannels: a channel's address and signing secret are stored encrypted, and the address is never shown again.
func TestChannels(t *testing.T) {
	c, admin, two := running(t)
	w := c.want(201, c.do("POST", "/apps/50/notifications", `{"kind":"webhook","name":" new ","url":" https://hooks.example.com/in/not-the-token ","events":["oom","crash","oom"]}`, "Cookie", two))
	made := decode[struct {
		ID     int
		Name   string
		Events []string
		Secret string `json:"signing_secret"`
	}](t, w)
	if made.Name != "new" || fmt.Sprint(made.Events) != "[crash oom]" || !strings.HasPrefix(made.Secret, "whsec_") || strings.Contains(w.Body.String(), "not-the-token") {
		t.Error(w.Body)
	}
	for column, want := range map[string]string{"url_encrypted": "https://hooks.example.com/in/not-the-token", "secret_encrypted": made.Secret} {
		token := c.text("SELECT "+column+" FROM notification_channels WHERE id = ?", made.ID)
		if plain, err := c.api.secrets.Decrypt(token); err != nil || plain != want {
			t.Errorf("%s: %q, %v", column, plain, err)
		}
	}
	list := c.want(200, c.do("GET", "/apps/50/notifications", "", "Cookie", two)).Body.String()
	if strings.Contains(list, "not-the-token") || strings.Contains(list, made.Secret) || !strings.Contains(list, "https://hooks.example.com/...") {
		t.Error(list)
	}
	if got := c.audited("notification.create"); strings.Contains(got, "not-the-token") || !strings.Contains(got, "host=hooks.example.com") {
		t.Error(got)
	}
	path := fmt.Sprint("/apps/50/notifications/", made.ID)
	c.want(422, c.do("PATCH", path, `{"name":"x","url":"https://inside.example.com/"}`, "Cookie", two))
	c.want(422, c.do("PATCH", path, `{"name":"x","events":["nope"]}`, "Cookie", two))
	if got := c.text("SELECT CONCAT(name, ' ', url_host) FROM notification_channels WHERE id = ?", made.ID); got != "new hooks.example.com" {
		t.Error("a refused change was stored:", got)
	}
	c.want(200, c.do("PATCH", path, `{"name":"other","enabled":false,"events":["rollback"]}`, "Cookie", admin))

	add := func() *httptest.ResponseRecorder {
		return c.do("POST", "/apps/50/notifications", `{"kind":"slack","name":"s","url":"https://hooks.slack.com/services/T/B/x","events":["oom"]}`, "Cookie", two)
	}
	if got := c.together(add, add, add); got[201] != 1 || got[409] != 2 {
		t.Error("one place left:", got)
	}
	c.exec("INSERT INTO notification_outbox (channel_id, app_id, event, message, status, attempts, next_attempt_at, created_at) VALUES (?, 50, 'oom', 'x', 'pending', 0, ?, ?)", made.ID, store.Now(), store.Now())
	c.want(204, c.do("DELETE", path, "", "Cookie", two))
	c.want(404, c.do("DELETE", path, "", "Cookie", two))
	c.want(404, c.do("DELETE", "/apps/50/notifications/1", "", "Cookie", two)) // another app's
	c.exec("UPDATE apps SET status = 'suspended', suspended_via = 'admin' WHERE id = 50")
	c.want(409, c.do("PATCH", "/apps/50/notifications/2", `{}`, "Cookie", two))
	c.want(409, c.do("POST", "/apps/50/notifications/2/test", "", "Cookie", two))
	c.want(204, c.do("DELETE", "/apps/50/notifications/2", "", "Cookie", two)) // leaving is always possible
}

func TestChannelTest(t *testing.T) {
	c, _, two := running(t)
	try := func() string {
		c.t.Helper()
		return c.want(200, c.do("POST", "/apps/50/notifications/2/test", "", "Cookie", two)).Body.String()
	}
	status := func() string {
		return c.text("SELECT CONCAT(last_status, ' ', COALESCE(last_error, '-')) FROM notification_channels WHERE id = 2")
	}
	if got := try(); got != `{"status":"sent","error":null}` || status() != "sent -" {
		t.Error(got, status())
	}
	h, body := c.services.Headers, c.services.Posted
	if h["X-PicoPaaS-Signature"] != notify.Sign("not-the-password", h["X-PicoPaaS-Timestamp"], body) || !bytes.Contains(body, []byte(`"event":"test"`)) {
		t.Errorf("%v %s", h, body)
	}
	c.services.Answers = map[string]int{"/in/not-the-token": 503}
	if got := try(); got != `{"status":"failed","error":"HTTP 503"}` || status() != "failed HTTP 503" {
		t.Error("nothing tries this again:", got, status())
	}
	c.services.Names["hooks.example.com"] = []string{"169.254.169.254"} // since it was saved
	c.services.Calls()
	if got := try(); !strings.Contains(got, "must be a public host") || len(c.services.Calls()) != 0 {
		t.Error(got)
	}
	c.exec("UPDATE notification_channels SET url_encrypted = 'x' WHERE id = 2")
	if got := try(); got != `{"status":"failed","error":"could not decrypt value"}` {
		t.Error(got)
	}
	try()
	c.want(429, c.do("POST", "/apps/50/notifications/2/test", "", "Cookie", two))
	if got := c.text("SELECT COUNT(*) FROM notification_outbox WHERE status = 'pending'"); got != "0" {
		t.Error(got, "tests are waiting to be sent again")
	}
}

// TestDelivery: failed messages are tried again later, up to four times, and an address that hangs doesn't hold up others.
func TestDelivery(t *testing.T) {
	c, _, _ := running(t)
	ctx := context.Background()
	seal := func(s string) string { token, _ := c.api.secrets.Encrypt(s); return token }
	c.exec("INSERT INTO notification_channels (id, app_id, kind, name, url_encrypted, url_host, events, enabled, created_at) VALUES (3, 50, 'slack', 's', ?, 'hooks.slack.com', '[]', TRUE, ?)",
		seal("https://hooks.slack.com/services/x"), store.Now())
	queue := func(channel int, message string) {
		c.exec("INSERT INTO notification_outbox (channel_id, app_id, event, message, status, attempts, next_attempt_at, created_at) VALUES (?, 50, 'oom', ?, 'pending', 0, '2026-01-01 00:00:00', '2026-01-01 00:00:00')",
			channel, message)
	}
	deliver := func() int {
		c.t.Helper()
		if err := c.api.work.Deliver(ctx); err != nil {
			t.Fatal(err)
		}
		return len(c.services.Calls())
	}
	row := func(message string) string {
		return c.text("SELECT CONCAT(status, ' ', attempts, ' ', COALESCE(last_error, '-')) FROM notification_outbox WHERE message = ?", message)
	}
	c.services.Calls()
	queue(2, "a")
	queue(3, "b")
	if n := deliver(); n != 2 || row("a") != "sent 1 -" || row("b") != "sent 1 -" || deliver() != 0 {
		t.Error(n, row("a"), row("b"))
	}

	c.services.Answers = map[string]int{"/in/not-the-token": 1} // hangs
	queue(2, "c")
	queue(2, "d")
	queue(3, "e")
	if n := deliver(); n != 2 || row("c") != "pending 1 timed out" || row("d") != "pending 0 -" || row("e") != "sent 1 -" {
		t.Error(n, row("c"), row("d"), row("e"))
	}
	if got := c.text("SELECT COUNT(*) FROM notification_outbox WHERE status = 'pending' AND next_attempt_at > ?", store.At(time.Now().Add(4*time.Minute))); got != "2" {
		t.Error(got, "of 2 messages wait for the address")
	}

	c.services.Answers["/in/not-the-token"] = 500
	c.exec("DELETE FROM notification_outbox")
	queue(2, "f")
	for i, want := range []string{"pending 1 HTTP 500", "pending 2 HTTP 500", "pending 3 HTTP 500", "failed 4 HTTP 500"} {
		c.exec("UPDATE notification_outbox SET next_attempt_at = '2026-01-01 00:00:00'")
		if n := deliver(); n != 1 || row("f") != want {
			t.Error(i, n, row("f"))
		}
	}
	c.services.Answers["/in/not-the-token"] = 404
	queue(2, "g")
	if deliver(); row("g") != "failed 1 HTTP 404" {
		t.Error("an address that is wrong stays wrong:", row("g"))
	}
	c.services.Answers["/in/not-the-token"] = 2
	queue(2, "h")
	if deliver(); row("h") != "pending 1 destination not allowed or unreachable" {
		t.Error(row("h"))
	}
	c.exec("UPDATE notification_channels SET enabled = FALSE WHERE id = 3")
	queue(3, "i")
	if n := deliver(); n != 0 || row("i") != "failed 0 channel removed or disabled" {
		t.Error(n, row("i"))
	}

	stopped, stop := context.WithCancel(ctx)
	stop()
	queue(2, "j")
	if err := c.api.work.Deliver(stopped); err == nil || row("j") != "pending 0 -" {
		t.Error("a shutdown counts as a failure:", err, row("j"))
	}
	if err := store.PurgeNotices(ctx, c.db, 7*24*time.Hour); err != nil {
		t.Error(err)
	}
	if got := c.text("SELECT COUNT(*) FROM notification_outbox WHERE status != 'pending'"); got != "0" {
		t.Error(got, "old messages are left")
	}
}

// --- deploy hooks ---

// TestHookToken: a token is stored as a hash, is replaced or revoked at once, and dies with its maker's rights.
func TestHookToken(t *testing.T) {
	c, admin, two := running(t)
	call := func(token string) int {
		return c.do("POST", "/hooks/deploy", "", "Authorization", "bearer "+token).Code
	}
	c.want(200, c.do("POST", "/hooks/deploy/"+hookToken, ""))
	w := c.want(201, c.do("POST", "/apps/50/deploy-hook", "", "Cookie", two))
	made := decode[struct{ Token, URL, Prefix string }](t, w)
	if !security.IsHookToken(made.Token) || made.URL != "https://platform.picopaas.xyz/hooks/deploy/"+made.Token || c.text("SELECT deploy_hook_hash FROM apps WHERE id = 50") != security.HashAPIKey(made.Token) {
		t.Error(w.Body)
	}
	if call(hookToken) != 404 || call(made.Token) != 200 {
		t.Error("the old token works, or the new one doesn't")
	}
	if got := c.want(200, c.do("GET", "/apps/50/deploy-hook", "", "Cookie", two)).Body.String(); strings.Contains(got, made.Token) || strings.Contains(got, `"last_triggered_at":null`) {
		t.Error(got)
	}
	if got := c.audited("app.deploy_hook_rotate") + c.audited("app.deploy_hook_trigger"); strings.Contains(got, made.Token) || !strings.Contains(got, "prefix="+made.Prefix) {
		t.Error(got)
	}
	if got := c.text("SELECT actor_email FROM audit_log WHERE action = 'app.deploy_hook_trigger' ORDER BY id DESC LIMIT 1"); got != "deploy-hook:"+made.Prefix {
		t.Error(got)
	}

	// only owners manage it, and only in the browser
	c.exec("UPDATE project_members SET role = 'member' WHERE user_id = 1 AND project_id = 50")
	c.want(403, c.do("POST", "/apps/50/deploy-hook", "", "Cookie", admin))
	c.want(403, c.do("DELETE", "/apps/50/deploy-hook", "", "Cookie", admin))
	_, key := c.key(two, "")
	c.want(403, c.do("POST", "/apps/50/deploy-hook", "", "Authorization", "Bearer "+key))
	c.want(403, c.do("DELETE", "/apps/50/deploy-hook", "", "Authorization", "Bearer "+key))

	c.exec("UPDATE project_members SET role = 'member' WHERE user_id = 2 AND project_id = 50")
	if call(made.Token) != 404 {
		t.Error("the hook of someone who isn't an owner anymore works")
	}
	c.exec("UPDATE project_members SET role = 'owner' WHERE user_id = 2 AND project_id = 50")
	if call(made.Token) != 404 || c.text("SELECT COUNT(*) FROM apps WHERE deploy_hook_hash IS NOT NULL") != "0" {
		t.Error("it came back with the role")
	}
	for range 2 {
		c.want(204, c.do("DELETE", "/apps/50/deploy-hook", "", "Cookie", two))
	}
	c.want(201, c.do("POST", "/apps/20/deploy-hook", "", "Cookie", two)) // an app without a project is its maker's
}

// TestHookImage: a token can't bring in another image, whatever it asks for.
func TestHookImage(t *testing.T) {
	c, _, _ := running(t)
	long := "sha256:" + strings.Repeat("a", 64)
	for body, want := range map[string]string{
		"": "200 reg.example.com/app:1", "null": "200 reg.example.com/app:1", "{}": "200 reg.example.com/app:1", `{"tag":null}`: "200 reg.example.com/app:1", `{"tag":"1"}`: "200 reg.example.com/app:1",
		`{"tag":"2"}`: "200 reg.example.com/app:2", `{"digest":"` + long + `"}`: "200 reg.example.com/app@" + long,
		`{"tag":"x/y"}`: "422 reg.example.com/app:1", `{"tag":"a@` + long + `"}`: "422 reg.example.com/app:1", `{"tag":""}`: "422 reg.example.com/app:1", `{"tag":5}`: "422 reg.example.com/app:1", `{"tag":"1\n"}`: "422 reg.example.com/app:1",
		`{"digest":"sha256:1"}`: "422 reg.example.com/app:1", `{"image":"evil.example.com/x"}`: "422 reg.example.com/app:1", `{"tag":"2","digest":"` + long + `"}`: "422 reg.example.com/app:1",
		`{"tag":"` + strings.Repeat("a", 129) + `"}`: "422 reg.example.com/app:1", "[]": "422 reg.example.com/app:1", `"2"`: "422 reg.example.com/app:1",
	} {
		c.exec("UPDATE apps SET image = 'reg.example.com/app:1', status = 'running' WHERE id = 50")
		c.exec("DELETE FROM auth_throttle")
		w := c.do("POST", "/hooks/deploy/"+hookToken, body)
		if got := fmt.Sprint(w.Code, " ", c.text("SELECT image FROM apps WHERE id = 50")); got != want {
			t.Errorf("%s: %s, want %s: %s", body, got, want, w.Body)
		}
	}
}

func TestHookBlocked(t *testing.T) {
	c, _, _ := running(t)
	call := func() (int, string) {
		c.exec("DELETE FROM auth_throttle")
		w := c.do("POST", "/hooks/deploy/"+hookToken, `{"tag":"2"}`)
		return w.Code, w.Body.String()
	}
	for _, tt := range [][3]string{
		{"UPDATE apps SET sleeping = TRUE WHERE id = 50", "UPDATE apps SET sleeping = FALSE WHERE id = 50", "asleep"},
		{"UPDATE apps SET status = 'suspended' WHERE id = 50", "UPDATE apps SET status = 'running' WHERE id = 50", "app is suspended"},
		{"UPDATE projects SET status = 'suspended' WHERE id = 50", "UPDATE projects SET status = 'active' WHERE id = 50", "project is suspended"},
		{"UPDATE users SET status = 'suspended' WHERE id = 2", "UPDATE users SET status = 'active' WHERE id = 2", "owner account"},
	} {
		c.exec(tt[0])
		if code, body := call(); code != 409 || !strings.Contains(body, tt[2]) || c.text("SELECT image FROM apps WHERE id = 50") != "reg.example.com/app:1" {
			t.Errorf("%s: %d %s", tt[2], code, body)
		}
		c.exec(tt[1])
	}
	// the same while the registry is asked
	for change, want := range map[string]int{"UPDATE apps SET sleeping = TRUE WHERE id = 50": 409, "UPDATE apps SET status = 'suspended' WHERE id = 50": 409,
		"UPDATE apps SET deploy_hook_hash = NULL WHERE id = 50": 404, "UPDATE apps SET deleted_at = '2026-01-01 00:00:00' WHERE id = 50": 404} {
		c.exec("UPDATE apps SET sleeping = FALSE, status = 'running', deleted_at = NULL WHERE id = 50")
		c.hooked()
		c.api.work.Images = slowImages{knownImages, func() { c.exec(change) }}
		if code, body := call(); code != want || c.text("SELECT image FROM apps WHERE id = 50") != "reg.example.com/app:1" {
			t.Errorf("%s meanwhile: %d %s", change, code, body)
		}
	}
}

// TestHookWithABadImage: an image that is too big or can't be read isn't deployed, whether the hook names it or it is the
// app's own, and only the registry's problems are worth another try.
func TestHookWithABadImage(t *testing.T) {
	c, _, _ := running(t)
	for _, tt := range []struct {
		image, body string
		want        int
	}{{"reg.example.com/down:1", "", 502}, {"reg.example.com/big:1", "", 422}, {"reg.example.com/down:0", `{"tag":"1"}`, 422}, {"reg.example.com/big:0", `{"tag":"1"}`, 422}} {
		c.exec("UPDATE apps SET image = ?, image_digest = 'sha256:new', status = 'running' WHERE id = 50", tt.image)
		c.want(tt.want, c.do("POST", "/hooks/deploy/"+hookToken, tt.body))
		if got := c.text("SELECT CONCAT(image, ' ', image_digest, ' ', status) FROM apps WHERE id = 50"); got != tt.image+" sha256:new running" {
			t.Errorf("%s %s: %s", tt.image, tt.body, got)
		}
	}
}

// TestHookThrottles: guessing locks an address out, also for a token that works.
func TestHookThrottles(t *testing.T) {
	c, _, _ := running(t)
	call := func(token, from string) int {
		return c.do("POST", "/hooks/deploy/"+token, "", "X-Forwarded-For", from).Code
	}
	for i := range 10 {
		if got := call(fmt.Sprint("guess-", i), "9.9.9.9"); got != 404 {
			t.Fatal(got)
		}
	}
	if call(hookToken, "9.9.9.9") != 429 || call(hookToken, "8.8.8.8") != 200 {
		t.Error("guessing isn't limited, or limits others")
	}
	for i := range 11 {
		call(hookToken, fmt.Sprint("7.7.7.", i))
	}
	if got := call(hookToken, "6.6.6.6"); got != 429 {
		t.Error("one hook from many addresses:", got)
	}
	for i := range 30 {
		if got := c.do("POST", "/hooks/deploy", `{"tag":"2"}`, "X-Forwarded-For", "5.5.5.5").Code; got != 404 && i < 10 {
			t.Fatal(i, got)
		}
	}
}

// TestTokensStayOutOfLogs: the access log has a path without the token in it, however that is written.
func TestTokensStayOutOfLogs(t *testing.T) {
	c, _, _ := running(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	out, old := os.Stdout, slog.Default()
	os.Stdout = w
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	for _, path := range []string{"/hooks/deploy/" + hookToken, "/%68ooks/deploy/" + hookToken, "/hooks%2Fdeploy%2F" + hookToken, "/invites/" + hookToken + "/accept", "/hooks/deploy/" + hookToken + "/", "//hooks/deploy/" + hookToken,
		"/kaisen/bundles/" + hookToken + ".tar.gz"} {
		req := httptest.NewRequest("POST", "http://localhost/", nil)
		if req.URL, err = url.Parse("http://localhost" + path); err != nil {
			t.Fatal(err)
		}
		c.api.ServeHTTP(httptest.NewRecorder(), req)
	}
	os.Stdout = out
	slog.SetDefault(old)
	w.Close()
	lines, _ := io.ReadAll(r)
	if n := strings.Count(string(lines), "redacted"); n != 7 || strings.Contains(string(lines)+logged.String(), strings.Repeat("0", 20)) {
		t.Errorf("%d of 7 paths have no token:\n%s%s", n, lines, &logged)
	}
}
