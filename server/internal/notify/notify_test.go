package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/netsafe"
)

type golden struct {
	Names  map[string][]string
	URLs   []struct{ Kind, URL, Host, Error string }
	Bodies []struct {
		Kind, Event, Name, Text, Body, Signature string
		At                                       time.Time
	}
	Titles [][2]string
}

func load(t *testing.T) *golden {
	raw, err := os.ReadFile("../../testdata/channels.json")
	if err != nil {
		t.Fatal(err)
	}
	g := &golden{}
	if err := json.Unmarshal(raw, g); err != nil || len(g.URLs) < 1000 || len(g.Bodies) < 80 {
		t.Fatal(len(g.URLs), len(g.Bodies), err)
	}
	return g
}

func (g *golden) resolve(_ context.Context, host string) (out []netip.Addr, err error) {
	ips, ok := g.Names[host]
	if !ok {
		return nil, errors.New("no such host")
	}
	for _, ip := range ips {
		out = append(out, netip.MustParseAddr(ip))
	}
	return out, nil
}

func TestHostsMatchPython(t *testing.T) {
	g := load(t)
	accepted := 0
	for _, c := range g.URLs {
		host, err := Host(context.Background(), c.Kind, c.URL, g.resolve)
		msg := ""
		if err != nil {
			msg = err.Error()
		} else {
			accepted++
		}
		if host != c.Host || msg != c.Error {
			t.Errorf("%s %q: %q %q, want %q %q", c.Kind, c.URL, host, msg, c.Host, c.Error)
		}
	}
	if accepted < 50 {
		t.Error("only", accepted, "were accepted")
	}
}

func TestBodiesMatchPython(t *testing.T) {
	g := load(t)
	for _, c := range g.Bodies {
		m := Message{App: 7, Name: c.Name, Event: c.Event, Text: c.Text, Link: "https://platform.picopaas.xyz/apps/7", At: c.At}
		body, err := m.Body(c.Kind)
		if err != nil || string(body) != c.Body {
			t.Errorf("%s %s: %v\n%s\n%s", c.Kind, c.Event, err, body, c.Body)
		}
		if s := Sign("whsec_x", "1767323045", body); s != c.Signature {
			t.Errorf("%s %s: signed %s, want %s", c.Kind, c.Event, s, c.Signature)
		}
	}
	for i, title := range g.Titles {
		if Titles[i].K != title[0] || Titles[i].V != title[1] || len(Titles) != len(g.Titles) {
			t.Errorf("event %d is %v, want %v", i, Titles[i], title)
		}
	}
}

func TestHeaders(t *testing.T) {
	now := time.Unix(1767323045, 0)
	if h := Headers("", nil, now); len(h) != 2 || h["Content-Type"] != "application/json" {
		t.Error("without a secret:", h)
	}
	h := Headers("whsec_x", []byte("{}"), now)
	if h["X-PicoPaaS-Timestamp"] != "1767323045" || h["X-PicoPaaS-Signature"] != Sign("whsec_x", "1767323045", []byte("{}")) {
		t.Error(h)
	}
	if a, b := NewSecret(), NewSecret(); a == b || len(a) != 38 || !strings.HasPrefix(a, "whsec_") {
		t.Error(a, b)
	}
}

// notes is text that several goroutines write.
type notes struct {
	mu   sync.Mutex
	text string
}

func (n *notes) Write(b []byte) (int, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.text += string(b)
	return len(b), nil
}

// take returns the text and starts over.
func (n *notes) take() (text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	text, n.text = n.text, ""
	return text
}

// TestPost sends to a server on this machine, which only the test's own dialer can reach.
func TestPost(t *testing.T) {
	var logged, seen notes
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(old)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(&seen, "%s %s%s %s %s\n", r.Method, r.Host, r.URL.Path, r.Header.Get("X-A"), body)
		switch path, _, _ := strings.Cut(r.URL.Path[1:], "/"); path {
		case "moved":
			http.Redirect(w, r, "https://hooks.example.com/ok", http.StatusFound)
		case "slow":
			<-r.Context().Done()        // until the client gives up
			panic(http.ErrAbortHandler) // no answer: one could still arrive while the client closes the connection
		case "cut":
			panic(http.ErrAbortHandler)
		}
	}))
	defer srv.Close()
	srv.Config.ErrorLog = nil
	public := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
	}
	c := New(netsafe.Dialer{Resolve: public, Connect: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}})
	c.http.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	post := func(address string) (int, error) {
		return c.Post(context.Background(), address, []byte("hello"), map[string]string{"X-A": "b"})
	}
	status, err := post("https://example.com/ok")
	if got := seen.take(); status != 200 || err != nil || got != "POST example.com/ok b hello\n" {
		t.Error(status, err, got)
	}
	status, err = post("https://example.com/moved")
	if got := seen.take(); status != 302 || err != nil || strings.Count(got, "\n") != 1 {
		t.Error("a redirect was followed:", status, err, got)
	}
	patience := c.http.Timeout
	c.http.Timeout = 200 * time.Millisecond
	if _, err := post("https://example.com/slow"); err != ErrTimeout {
		t.Error(err)
	}
	c.http.Timeout = patience
	for _, address := range []string{"https://example.com/cut/not-the-token", "https://other.example.net/not-the-token", "http://example.com/ok", "https://exa mple.com/", ":"} {
		if _, err := post(address); err != ErrUnreachable {
			t.Errorf("%s: %v", address, err)
		}
	}
	if text := logged.take(); strings.Contains(text, "not-the-token") {
		t.Error("a channel's address was logged:", text)
	}

	// the client as the server uses it doesn't connect to this machine
	seen.take()
	_, err = New(netsafe.Dialer{}).Post(context.Background(), srv.URL, nil, nil)
	if got := seen.take(); err != ErrUnreachable || got != "" {
		t.Error("reached a private address:", err, got)
	}
	if ips, err := New(netsafe.Dialer{}).Resolve(context.Background(), "127.0.0.1"); err != nil || len(ips) != 1 {
		t.Error(ips, err)
	}
}

// FuzzHost: an accepted address is one that the HTTP client reads the same way, with a host that was checked.
func FuzzHost(f *testing.F) {
	for _, s := range []string{"https://hooks.slack.com/services/T/B/x", "https://a@b.example.com/", "https://[::1]:443/", "https://hooks.slack.com\\@evil.example.com/services/"} {
		f.Add(s, uint8(0))
		f.Add(s, uint8(2))
	}
	f.Fuzz(func(t *testing.T, address string, kind uint8) {
		asked := ""
		host, err := Host(context.Background(), []string{"slack", "discord", "webhook"}[kind%3], address, func(_ context.Context, h string) ([]netip.Addr, error) {
			asked = h
			return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
		})
		if err != nil {
			return
		}
		req, err := http.NewRequest(http.MethodPost, address, nil)
		if err != nil || req.URL.Scheme != "https" || req.URL.User != nil || strings.TrimRight(strings.ToLower(req.URL.Hostname()), ".") != host {
			t.Fatalf("%q: checked %q, %v", address, host, err)
		}
		if ip, err := netip.ParseAddr(host); err == nil && !netsafe.Public(ip) || kind%3 == 2 && err != nil && asked == "" {
			t.Fatalf("%q: %q was accepted unchecked", address, host)
		}
	})
}
