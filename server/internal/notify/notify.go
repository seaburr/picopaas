// Package notify makes and sends the messages of notification channels: Slack, Discord, and signed ones to any public
// address. Port of the parts of app/notifications.py that need no database, and of app/providers/notify.py.
//
// A channel's address is a secret, since whoever has it can post there. Messages have an app's name, texts of the platform
// and a link; never env vars, logs or credentials.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/seaburr/picopaas/server/internal/netsafe"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
)

const (
	URLMax  = 512
	NameMax = 60

	Test        = "test" // the event of a test message; no channel subscribes to it
	TestMessage = "This is a test message from PicoPaaS."
)

// Titles are the events that a channel can subscribe to, in the order they are shown.
var Titles = pyjson.Obj{{K: "deploy_succeeded", V: "Deploy succeeded"}, {K: "deploy_failed", V: "Deploy failed"}, {K: "rollback", V: "Automatic rollback"},
	{K: "crash", V: "App crashed or restarted"}, {K: "oom", V: "App ran out of memory"}, {K: "backup_failed", V: "Backup failed"},
	{K: "app_suspended", V: "App suspended"}, {K: "quota_exceeded", V: "Storage or database quota reached"},
	{K: "moved_out", V: "App moved out of Kaisen"}}

// Resolver looks up a name's addresses.
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

var (
	slackPaths = []string{"/services/", "/workflows/", "/triggers/"}
	inside     = []string{".local", ".internal", ".localhost", ".svc", ".cluster.local", ".lan", ".home.arpa"}

	errInvalid   = errors.New("That URL isn't valid.")
	errNotPublic = errors.New("That address isn't allowed: it must be a public host.")
)

func startsWith(s string, any []string) bool {
	return slices.ContainsFunc(any, func(p string) bool { return strings.HasPrefix(s, p) })
}

// Host returns the host of a channel's address, or an error for its owner. An address of their own must lead to the public
// internet. It is checked again when something is sent, and the connection only goes to addresses that were checked.
func Host(ctx context.Context, kind, address string, resolve Resolver) (string, error) {
	if address == "" || utf8.RuneCountInString(address) > URLMax || strings.ContainsFunc(address, pyval.Space) {
		return "", errInvalid
	}
	u, err := url.Parse(address)
	if err != nil {
		return "", errInvalid
	}
	port := 443
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port > 65535 {
			return "", errInvalid
		}
	}
	host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	switch {
	case u.Scheme != "https" || host == "":
		return "", errors.New("The URL must start with https://")
	case u.User != nil:
		return "", errors.New("The URL can't contain a username or password.")
	case u.Fragment != "":
		return "", errors.New("The URL can't contain a fragment.")
	case port != 443:
		return "", errors.New("Only the default HTTPS port is allowed.")
	}
	switch path := u.EscapedPath(); kind {
	case "slack":
		if host != "hooks.slack.com" || !startsWith(path, slackPaths) {
			return "", errors.New("A Slack URL looks like https://hooks.slack.com/services/...")
		}
		return host, nil
	case "discord":
		if host != "discord.com" && host != "discordapp.com" || !strings.HasPrefix(path, "/api/webhooks/") {
			return "", errors.New("A Discord URL looks like https://discord.com/api/webhooks/...")
		}
		return host, nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !netsafe.Public(ip) {
			return "", errNotPublic
		}
		return host, nil
	}
	name, err := idna.Lookup.ToASCII(host)
	if err != nil || !strings.Contains(name, ".") || slices.ContainsFunc(inside, func(end string) bool { return strings.HasSuffix(name, end) }) {
		return "", errNotPublic
	}
	ips, err := resolve(ctx, name)
	if err != nil || len(ips) == 0 || slices.ContainsFunc(ips, func(ip netip.Addr) bool { return !netsafe.Public(ip) }) {
		return "", errNotPublic
	}
	return host, nil
}

// Message is one event of an app.
type Message struct {
	App         int64
	Name        string // of the app
	Event, Text string
	Link        string // to the app's page
	At          time.Time
}

var slackText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

const discordMax = 1900

// Body is what a kind of channel gets.
func (m *Message) Body(kind string) ([]byte, error) {
	title := m.Event
	if t, ok := Titles.Get(m.Event); ok {
		title = t.(string)
	} else if m.Event == Test {
		title = "PicoPaaS test message"
	}
	var doc pyjson.Obj
	switch kind {
	case "slack":
		doc = pyjson.Obj{{K: "text", V: "*" + slackText.Replace(title) + "*: " + slackText.Replace(m.Name) + "\n" + slackText.Replace(m.Text) + "\n<" + m.Link + "|Open in PicoPaaS>"}}
	case "discord":
		text := []rune("**" + title + "**: " + m.Name + "\n" + m.Text + "\n" + m.Link)
		doc = pyjson.Obj{{K: "content", V: string(text[:min(len(text), discordMax)])}, {K: "allowed_mentions", V: pyjson.Obj{{K: "parse", V: []any{}}}}}
	default:
		at := m.At.UTC().Format("2006-01-02T15:04:05.000000")
		doc = pyjson.Obj{{K: "event", V: m.Event}, {K: "title", V: title}, {K: "message", V: m.Text}, {K: "app", V: pyjson.Obj{{K: "id", V: m.App}, {K: "name", V: m.Name}}},
			{K: "url", V: m.Link}, {K: "at", V: strings.TrimSuffix(at, ".000000") + "+00:00"}}
	}
	return pyjson.Marshal(doc, pyjson.Options{Compact: true, ASCII: true})
}

// NewSecret makes the key that a channel's messages are signed with.
func NewSecret() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b) // never fails
	return "whsec_" + base64.RawURLEncoding.EncodeToString(b)
}

// Sign lets a receiver check that a message is ours and when it was sent.
func Sign(secret, timestamp string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(timestamp + "."))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// Headers are a message's headers. secret is "" for a channel without one.
func Headers(secret string, body []byte, now time.Time) map[string]string {
	h := map[string]string{"Content-Type": "application/json", "User-Agent": "PicoPaaS-Notifier/1"}
	if secret != "" {
		at := strconv.FormatInt(now.Unix(), 10)
		h["X-PicoPaaS-Timestamp"], h["X-PicoPaaS-Signature"] = at, Sign(secret, at, body)
	}
	return h
}

// ErrTimeout and ErrUnreachable are why nothing answered. Channels show them, so they don't say more.
var (
	ErrTimeout     = errors.New("timed out")
	ErrUnreachable = errors.New("destination not allowed or unreachable")
)

// Client sends messages.
type Client interface {
	Resolve(ctx context.Context, host string) ([]netip.Addr, error)
	Post(ctx context.Context, address string, body []byte, headers map[string]string) (status int, err error)
}

const (
	connectWithin = 3 * time.Second // so that an address where nothing is costs little (K230)
	postWithin    = 8 * time.Second
)

// HTTP sends them for real, to public addresses only. It follows no redirect and doesn't read what comes back.
type HTTP struct{ http *http.Client }

// New makes an HTTP client that connects through d.
func New(d netsafe.Dialer) *HTTP {
	if d.Connect == nil {
		d.Connect = (&net.Dialer{Timeout: connectWithin}).DialContext
	}
	return &HTTP{d.Client(postWithin)}
}

func (*HTTP) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func (h *HTTP) Post(ctx context.Context, address string, body []byte, headers map[string]string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil || req.URL.Scheme != "https" {
		return 0, ErrUnreachable
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := h.http.Do(req)
	if err != nil {
		var e net.Error
		if errors.As(err, &e) && e.Timeout() {
			return 0, ErrTimeout
		}
		var where *url.Error // its text has the address, which is a secret
		if errors.As(err, &where) {
			err = where.Err
		}
		slog.Info("sending a notification failed", "err", err)
		return 0, ErrUnreachable
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}
