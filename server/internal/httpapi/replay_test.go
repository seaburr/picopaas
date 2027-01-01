package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// step is one request of the parity script with the Python server's masked answer (server/parity/parity.py records them).
type step struct {
	Name, Method, Path string
	Body               *string // one byte per character
	Headers            map[string]string
	Save               string
	Want               struct {
		Status  int
		Headers map[string]string
		Body    string
	}
}

var masks = []struct {
	re *regexp.Regexp
	to string
}{
	{regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{6})?`), "<time>"},
	{regexp.MustCompile(`pp_sk_[0-9a-f]{64}`), "<key>"},
	{regexp.MustCompile(`Check the name and tag\. If it's private, add a login for its registry\.`), "Check the name and tag, and make the image public in your registry."}, // Python has no private images
	{regexp.MustCompile(`pp_sk_[0-9a-f]{8}`), "<prefix>"},
	{regexp.MustCompile(`eyJ[\w-]+\.[\w-]+\.[\w-]+`), "<jwt>"},
	{regexp.MustCompile(`expires=[^;]+`), "expires=<time>"},
	{regexp.MustCompile(`"(token|temporary_password|challenge_token)":"[\w-]{16,}"`), `"$1":"<random>"`},
	{regexp.MustCompile(`(KAISEN_BUNDLE_SHA256","undecryptable":false,"value":")[0-9a-f]{64}`), "${1}<hash>"},
	{regexp.MustCompile(`(KAISEN_BUNDLE_SHA256","value":")[0-9a-f]{64}`), "${1}<hash>"},
	{regexp.MustCompile(`pp_dh_[0-9a-f]{64}`), "<hook>"},
	{regexp.MustCompile(`pp_dh_[0-9a-f]+`), "<hook prefix>"},
	{regexp.MustCompile(`whsec_[\w-]+`), "<signing secret>"},
	{regexp.MustCompile(`/invite/[\w-]{43}`), "/invite/<random>"},
	{regexp.MustCompile(`("slug":"[a-z0-9-]*-)[0-9a-f]{4}"`), `$1<random>"`},
	{regexp.MustCompile(`\b[a-z]{3,}-[a-z]{3,}-[a-z0-9]{7}\b`), "<hostname>"},
	{regexp.MustCompile(`"(uptime_seconds|age_s|age_seconds)":\d+`), `"$1":"<seconds>"`},
	{regexp.MustCompile(`-\d{4}-\d\d-\d\d\.`), "-<day>."},
	{regexp.MustCompile(`"date":"\d{4}-\d\d-\d\d"`), `"date":"<day>"`},
	{regexp.MustCompile(`\b\d\d:\d\d UTC`), "<clock> UTC"},
	{regexp.MustCompile(`\b[\d.]+ \w+ ago\b`), "<age> ago"},
	{regexp.MustCompile(`X-Amz-Credential=[^&"]+`), "X-Amz-Credential=<key and day>"},
	{regexp.MustCompile(`X-Amz-Date=\w+`), "X-Amz-Date=<time>"},
	{regexp.MustCompile(`X-Amz-Signature=[0-9a-f]{64}`), "X-Amz-Signature=<signature>"},
}

var day = regexp.MustCompile(`\b20\d{6}\b`)

// snow falls for a few weeks a year, and the recording was made in one of them.
var snow = regexp.MustCompile(`"snow":(true|false)`)

// thisMonth is what was spent since the month began. The script spends some 25 hours ago, which was last month while this one
// is younger than that.
var thisMonth = regexp.MustCompile(`"month_usd":[\d.]+`)

func season(body string) string {
	body = snow.ReplaceAllString(body, `"snow":"<season>"`)
	if now := time.Now().UTC(); now.Add(-25*time.Hour-time.Minute).Month() != now.Month() {
		body = thisMonth.ReplaceAllString(body, `"month_usd":"<not yet>"`)
	}
	return body
}

func mask(s string) string {
	for _, m := range masks {
		s = m.re.ReplaceAllString(s, m.to)
	}
	return s
}

var variable = regexp.MustCompile(`\{\{(\w+)\}\}`)

// TestReplay sends the recorded script and expects the Python server's answers: status, headers and body.
func TestReplay(t *testing.T) {
	storetest.SQLiteOnly(t) // row ids, sort order and case rules differ by database; parity/run.sh compares those live
	raw, err := os.ReadFile("../../testdata/replay.json")
	if err != nil {
		t.Fatal(err)
	}
	var steps []step
	if err := json.Unmarshal(raw, &steps); err != nil {
		t.Fatal(err)
	}
	if len(steps) < 400 {
		t.Fatalf("only %d steps", len(steps))
	}
	root := strings.Repeat("root-key-for-tests-", 2)
	c := start(t, map[string]string{"ROOT_MANAGEMENT_KEY": root, "VOLUMES_ENABLED": "1", "BACKUPS_ENABLED": "1", "BACKUP_BUCKET": "the-bucket", "BACKUP_REGION": "nyc3",
		"BACKUP_ACCESS_KEY_ID": "k", "BACKUP_SECRET_ACCESS_KEY": "not-the-password", "KAISEN_RUNTIME_IMAGE": "reg.example.com/kaisen-runtime:1"})
	vars := map[string]string{"host": "127.0.0.1:8000", "root": root, "now": time.Now().UTC().Format(time.DateTime)}
	other, err := fernet.New(base64.URLEncoding.EncodeToString([]byte("not-the-key-of-this-server-01234")))
	if err != nil {
		t.Fatal(err)
	}
	for name, seal := range map[string]func() (string, error){ // the values parity.py encrypts for its SQL steps
		"enc_plain":  func() (string, error) { return c.api.secrets.Encrypt("caf\u00e9 ${{ db.url }}") },
		"enc_secret": func() (string, error) { return c.api.secrets.Encrypt("not-the-password") },
		"enc_bytes":  func() (string, error) { return c.api.secrets.Encrypt("\xff\xfe") },
		"enc_peer": func() (string, error) {
			return c.api.secrets.Encrypt("https://OPS-9003.picopaas.xyz/x ops-9007.picopaas.xyz ops-9001.picopaas.xyz")
		},
		"enc_peer2": func() (string, error) { return c.api.secrets.Encrypt("https://ops-9005.picopaas.xyz") },
		"enc_other": func() (string, error) { return other.Encrypt("x") },
	} {
		if vars[name], err = seal(); err != nil {
			t.Fatal(err)
		}
	}
	fill := func(s string) string {
		return variable.ReplaceAllStringFunc(s, func(m string) string {
			name := strings.Trim(m, "{}")
			if minutes, err := strconv.Atoi(strings.TrimPrefix(name, "ago")); err == nil && strings.HasPrefix(name, "ago") {
				return time.Now().UTC().Add(-time.Duration(minutes) * time.Minute).Format(time.DateTime)
			}
			if minutes, err := strconv.Atoi(strings.TrimPrefix(name, "mid")); err == nil && strings.HasPrefix(name, "mid") {
				return time.Now().UTC().Add(30*time.Second - time.Duration(minutes)*time.Minute).Format(time.DateTime)
			}
			return vars[name]
		})
	}
	for _, st := range steps {
		if st.Method == "SQL" {
			c.exec(fill(st.Path))
			continue
		}
		if st.Method == "ID" {
			vars[strings.TrimPrefix(st.Save, "sql:")] = c.text(fill(st.Path))
			continue
		}
		w := c.replay(st, fill)
		if st.Method == "HEAD" {
			w.Body.Reset() // net/http doesn't send it
		}
		if w.Code < 300 || strings.HasPrefix(st.Save, "etag:") {
			remember(vars, st.Save, w)
		}
		check(t, st, w)
	}
}

func (c *client) replay(st step, fill func(string) string) *httptest.ResponseRecorder {
	var body []byte
	if st.Body != nil {
		for _, r := range fill(*st.Body) {
			body = append(body, byte(r))
		}
	}
	r := httptest.NewRequest(st.Method, "http://127.0.0.1:8000"+fill(st.Path), strings.NewReader(string(body)))
	if st.Body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range st.Headers {
		if k == "Host" {
			r.Host = v
			continue
		}
		r.Header.Set(k, fill(v))
	}
	w := httptest.NewRecorder()
	c.api.ServeHTTP(w, r)
	return w
}

func remember(vars map[string]string, save string, w *httptest.ResponseRecorder) {
	kind, name, _ := strings.Cut(save, ":")
	var body map[string]any
	d := json.NewDecoder(strings.NewReader(w.Body.String()))
	d.UseNumber()
	_ = d.Decode(&body)
	str := func(k string) string {
		switch v := body[k].(type) {
		case json.Number:
			return v.String()
		case string:
			return v
		}
		return ""
	}
	switch kind {
	case "cookie":
		vars[name] = strings.Split(w.Header().Get("Set-Cookie"), ";")[0]
	case "etag":
		vars[name] = w.Header().Get("ETag")
	case "key":
		vars[name], vars[name+"_id"] = str("key"), str("id")
	case "first":
		var list []struct{ ID json.Number }
		_ = json.Unmarshal(w.Body.Bytes(), &list)
		vars[name] = list[0].ID.String()
	case "json":
		v, field, _ := strings.Cut(name, ":")
		vars[v] = str(field)
	}
}

// readable writes bytes that aren't text the way the recording does.
func readable(s string) string {
	var b strings.Builder
	for i, r := range s {
		if _, n := utf8.DecodeRuneInString(s[i:]); r == utf8.RuneError && n == 1 {
			fmt.Fprintf(&b, `\x%02x`, s[i])
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func check(t *testing.T, st step, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != st.Want.Status {
		t.Errorf("%s: status %d, want %d (%s)", st.Name, w.Code, st.Want.Status, w.Body)
		return
	}
	for k, want := range st.Want.Headers {
		got := w.Header().Get(k)
		switch k {
		case "vary": // compression isn't ported
			want = strings.TrimSuffix(strings.ReplaceAll(want, "Accept-Encoding, ", ""), ", Accept-Encoding")
		case "retry-after":
			a, _ := strconv.Atoi(got)
			b, _ := strconv.Atoi(want)
			if a >= b-5 && a <= b+30 {
				continue
			}
		case "content-disposition": // today's date is in the name of an export
			got, want = day.ReplaceAllString(got, "<date>"), day.ReplaceAllString(want, "<date>")
		case "set-cookie":
			parts := strings.Split(mask(got), ";")
			for i, p := range parts {
				if parts[i] = strings.TrimSpace(p); i > 0 {
					parts[i] = strings.ToLower(parts[i])
				}
			}
			slices.Sort(parts)
			got = strings.Join(parts, "; ")
		}
		if got != want {
			t.Errorf("%s: %s = %q, want %q", st.Name, k, got, want)
		}
	}
	for k := range w.Header() {
		if _, ok := st.Want.Headers[strings.ToLower(k)]; !ok && k != "Etag" && k != "Content-Length" {
			t.Errorf("%s: unexpected header %s", st.Name, http.CanonicalHeaderKey(k))
		}
	}
	st.Want.Body = season(st.Want.Body)
	if got := season(mask(readable(w.Body.String()))); got != st.Want.Body {
		at := 0 // where they part
		for at < len(got) && at < len(st.Want.Body) && got[at] == st.Want.Body[at] {
			at++
		}
		at = max(0, at-150)
		t.Errorf("%s: body\n got  %.500s\n want %.500s", st.Name, got[at:], st.Want.Body[at:])
	}
}
