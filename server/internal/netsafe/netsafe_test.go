package netsafe

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPublicMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/addresses.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]bool
	if err := json.Unmarshal(raw, &want); err != nil || len(want) < 100 {
		t.Fatal(len(want), err)
	}
	for ip, public := range want {
		// Python calls the first addresses of ::/96 (old IPv4-compatible ones) public; nothing uses them
		if got := Public(netip.MustParseAddr(ip)); got != public && !(public && netip.MustParsePrefix("::/96").Contains(netip.MustParseAddr(ip))) {
			t.Errorf("%s: %v, want %v", ip, got, public)
		}
	}
	if Public(netip.Addr{}) || Public(netip.MustParseAddr("fe80::1%eth0")) || Public(netip.MustParseAddr("::ffff:10.0.0.1")) || !Public(netip.MustParseAddr("::ffff:1.1.1.1")) {
		t.Error("an address in another form")
	}
}

// TestDialer checks which addresses are tried, and that the name is only looked up once.
func TestDialer(t *testing.T) {
	refused := errors.New("refused")
	for name, tt := range map[string]struct {
		ips   string
		err   error  // what the first address answers
		tried string // in order
		want  error
	}{
		"public":              {"1.1.1.1 2606:4700::1", nil, "1.1.1.1:443", nil},
		"the first is down":   {"1.1.1.1 2606:4700::1", refused, "1.1.1.1:443 [2606:4700::1]:443", nil},
		"all are down":        {"1.1.1.1", refused, "1.1.1.1:443", refused},
		"wrapped IPv4":        {"::ffff:1.1.1.1", nil, "1.1.1.1:443", nil},
		"private":             {"10.0.0.1", nil, "", ErrNotPublic},
		"one of them private": {"1.1.1.1 169.254.169.254", nil, "", ErrNotPublic},
		"wrapped private":     {"::ffff:127.0.0.1", nil, "", ErrNotPublic},
		"none":                {"", nil, "", ErrNotPublic},
	} {
		lookups, tried := 0, []string{}
		d := Dialer{
			Resolve: func(context.Context, string) (out []netip.Addr, _ error) {
				lookups++
				for _, s := range strings.Fields(tt.ips) {
					out = append(out, netip.MustParseAddr(s))
				}
				return out, nil
			},
			Connect: func(_ context.Context, _, addr string) (net.Conn, error) {
				tried = append(tried, addr)
				if len(tried) == 1 && tt.err != nil {
					return nil, tt.err
				}
				return &net.TCPConn{}, nil
			},
		}
		_, err := d.DialContext(context.Background(), "tcp", "a.example.com:443")
		if !errors.Is(err, tt.want) || strings.Join(tried, " ") != tt.tried || lookups != 1 {
			t.Errorf("%s: %v after trying %v with %d lookups", name, err, tried, lookups)
		}
	}
	broken := Dialer{Resolve: func(context.Context, string) ([]netip.Addr, error) { return nil, refused }}
	if _, err := broken.DialContext(context.Background(), "tcp", "a:1"); !errors.Is(err, refused) {
		t.Error(err)
	}
	if _, err := broken.DialContext(context.Background(), "tcp", "a"); err == nil {
		t.Error("an address without a port")
	}
}

// TestClient uses the real resolver and a real server on this machine, which no client of ours may reach.
func TestClient(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "/again", http.StatusFound)
	}))
	defer srv.Close()
	t.Setenv("HTTP_PROXY", srv.URL)
	t.Setenv("HTTPS_PROXY", srv.URL)
	c := (&Dialer{}).Client(5 * time.Second)
	for _, url := range []string{srv.URL, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), "https://192.168.0.1/"} {
		if _, err := c.Get(url); !errors.Is(err, ErrNotPublic) {
			t.Errorf("%s: %v", url, err)
		}
	}
	if hits != 0 {
		t.Error("the server was reached")
	}
	open := &Dialer{Resolve: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	},
		Connect: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}}
	resp, err := open.Client(5 * time.Second).Get("http://a.example.com/")
	if err != nil || resp.StatusCode != 302 || hits != 1 {
		t.Errorf("%v, %d requests: redirects are the caller's to follow", err, hits)
	}
}
