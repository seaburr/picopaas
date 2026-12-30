package domains

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/seaburr/picopaas/server/internal/config"
)

func load(t testing.TB) *config.Config {
	t.Helper()
	c, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNormalize(t *testing.T) {
	c := load(t)
	for raw, want := range map[string]string{
		"blog.example.com": "blog.example.com", " HTTPS://Blog.Example.com/a/b?c ": "blog.example.com", "http://a.example.com.": "a.example.com", "example.com..": "example.com",
		"xn--bcher-kva.example": "xn--bcher-kva.example", strings.Repeat("a", 63) + ".example.com": strings.Repeat("a", 63) + ".example.com",
		"": "", "localhost": "", "a..example.com": "", "-a.example.com": "", "a-.example.com": "", "a_b.example.com": "", "a.example.c0m": "", "1.2.3.4": "", "[::1]": "", "a.example.com:80": "",
		"a.example.com\n": "a.example.com", "a.example.com\n/x": "", "a.example.com\n.": "", "a b.example.com": "", "\u0130.example.com": "", "ünï.example.com": "", "*.example.com": "",
		strings.Repeat("a", 64) + ".example.com": "", strings.Repeat("a.", 126) + "example": "", "user@a.example.com": "", "ftp://a.example.com": "",
		c.AppDomain: "", "a." + c.AppDomain: "", "A.B." + strings.ToUpper(c.AppDomain) + ".": "", c.CNAMETarget: "", "not" + c.AppDomain: "not" + c.AppDomain,
	} {
		got, err := Normalize(c, raw)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q = %q, %v; want %q", raw, got, err, want)
		}
	}
	c.CNAMETarget = "lb.example.org"
	if _, err := Normalize(c, "LB.example.org"); err == nil {
		t.Error("the platform's own host was accepted")
	}
}

func TestSubdomain(t *testing.T) {
	c := load(t)
	c.LegacyHosts, c.CNAMETarget = []string{"old." + c.AppDomain}, "Entry."+c.AppDomain
	for raw, ok := range map[string]bool{"blog": true, " blog\n": true, "a": true, "a-1": true, strings.Repeat("a", 63): true, "": false, "Blog": false, "a.b": false, "-a": false, "a-": false,
		"a\nb": false, "xn--a": false, "api": false, "old": false, "entry": false, strings.Repeat("a", 64): false} {
		if _, err := Subdomain(c, raw); (err == nil) != ok {
			t.Errorf("%q: %v", raw, err)
		}
	}
	if Challenge(c, "a.example.com") != "_picopaas-challenge.a.example.com" {
		t.Error("the challenge record's name changed: existing records would stop working")
	}
}

// records is a DNS of its own; a missing name has no records, and "broken" ones can't be read.
type records map[string][]string

func (r records) get(name string) ([]string, error) {
	if v := r[name]; len(v) == 1 && v[0] == "broken" {
		return nil, Error("broken " + name)
	}
	return r[name], nil
}
func (r records) TXT(_ context.Context, name string) ([]string, error) { return r.get(name) }
func (r records) addrs(name string) (out []netip.Addr, err error) {
	vs, err := r.get(name)
	for _, v := range vs {
		out = append(out, netip.MustParseAddr(v))
	}
	return out, err
}
func (r records) A(_ context.Context, name string) ([]netip.Addr, error) { return r.addrs("4 " + name) }
func (r records) AAAA(_ context.Context, name string) ([]netip.Addr, error) {
	return r.addrs("6 " + name)
}

func TestVerify(t *testing.T) {
	c := load(t)
	const host, token = "a.example.com", "the-token"
	txt, lb := "_picopaas-challenge."+host, c.CNAMETarget
	for _, tt := range []struct {
		name, want string // a mode, or part of the message
		dns        records
	}{
		{"direct", "direct", records{txt: {"other", token}, "4 " + lb: {"192.0.2.1"}, "4 " + host: {"192.0.2.1"}}},
		{"direct, IPv6", "direct", records{txt: {token}, "6 " + lb: {"2001:db8::1"}, "6 " + host: {"2001:db8::1"}}},
		{"Cloudflare", "cloudflare", records{txt: {token}, "4 " + lb: {"192.0.2.1"}, "4 " + host: {"104.16.0.1"}, "6 " + host: {"2606:4700::1"}}},
		{"partly Cloudflare", "not to the platform", records{txt: {token}, "4 " + lb: {"192.0.2.1"}, "4 " + host: {"104.16.0.1", "198.51.100.1"}}},
		{"elsewhere", "not to the platform", records{txt: {token}, "4 " + lb: {"192.0.2.1"}, "4 " + host: {"198.51.100.1"}}},
		{"no record", "isn't visible yet", records{"4 " + lb: {"192.0.2.1"}, "4 " + host: {"192.0.2.1"}}},
		{"empty record", "isn't visible yet", records{txt: {"", " "}}},
		{"wrong token", "doesn't match", records{txt: {token + "x", "the-toke"}}},
		{"no address", "doesn't resolve yet", records{txt: {token}, "4 " + lb: {"192.0.2.1"}}},
		{"our address unknown", "couldn't check the platform's address", records{txt: {token}, "4 " + host: {"198.51.100.1"}}},
		{"TXT fails", "broken " + txt, records{txt: {"broken"}}},
		{"our address fails", "broken 4 " + lb, records{txt: {token}, "4 " + lb: {"broken"}}},
		{"their IPv6 fails", "broken 6 " + host, records{txt: {token}, "4 " + host: {"192.0.2.1"}, "6 " + host: {"broken"}}},
	} {
		mode, err := Verify(context.Background(), c, tt.dns, host, token)
		if err != nil {
			mode = err.Error()
		}
		if !strings.Contains(mode, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, mode, tt.want)
		}
	}
	for _, empty := range []string{"", " ", "\n"} {
		if _, err := Verify(context.Background(), c, records{txt: {empty}, "4 " + lb: {"192.0.2.1"}, "4 " + host: {"192.0.2.1"}}, host, empty); err == nil {
			t.Errorf("a domain with the token %q was verified", empty)
		}
	}
}

func TestCloudflareRanges(t *testing.T) {
	if len(cloudflare) < 20 {
		t.Fatalf("only %d ranges", len(cloudflare))
	}
	for addr, want := range map[string]bool{"104.16.0.1": true, "2606:4700::1111": true, "192.0.2.1": false, "10.0.0.1": false, "::1": false} {
		if isCloudflare(netip.MustParseAddr(addr)) != want {
			t.Errorf("%s: want %v", addr, want)
		}
	}
}

// server answers one name on a local port: with its records, with "no such name", or with a server failure.
func server(t *testing.T) *net.Resolver {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var m dnsmessage.Message
			if m.Unpack(buf[:n]) != nil || len(m.Questions) != 1 {
				continue
			}
			q := m.Questions[0]
			h := dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: q.Class, TTL: 1}
			m.Response, m.RecursionAvailable, m.Additionals = true, true, nil
			switch q.Name.String() + q.Type.String() {
			case "a.example.com.TypeTXT":
				m.Answers = []dnsmessage.Resource{{Header: h, Body: &dnsmessage.TXTResource{TXT: []string{"in two ", "parts"}}}}
			case "a.example.com.TypeA":
				m.Answers = []dnsmessage.Resource{{Header: h, Body: &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}}}
			case "a.example.com.TypeAAAA":
				m.Answers = []dnsmessage.Resource{{Header: h, Body: &dnsmessage.AAAAResource{AAAA: netip.MustParseAddr("2001:db8::1").As16()}}}
			case "broken.example.com.TypeTXT", "broken.example.com.TypeA", "broken.example.com.TypeAAAA":
				m.RCode = dnsmessage.RCodeServerFailure
			default:
				m.RCode = dnsmessage.RCodeNameError
			}
			if out, err := m.Pack(); err == nil {
				_, _ = pc.WriteTo(out, from)
			}
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
}

func TestDNS(t *testing.T) {
	d, ctx := DNS{server(t)}, context.Background()
	if txt, err := d.TXT(ctx, "a.example.com"); err != nil || len(txt) != 1 || txt[0] != "in two parts" {
		t.Errorf("TXT: %q, %v", txt, err)
	}
	if a, err := d.A(ctx, "a.example.com"); err != nil || len(a) != 1 || a[0] != netip.MustParseAddr("192.0.2.1") {
		t.Errorf("A: %v, %v", a, err)
	}
	if a, err := d.AAAA(ctx, "a.example.com"); err != nil || len(a) != 1 || a[0] != netip.MustParseAddr("2001:db8::1") {
		t.Errorf("AAAA: %v, %v", a, err)
	}
	for name, wrong := range map[string]bool{"missing.example.com": false, "broken.example.com": true} {
		_, e1 := d.TXT(ctx, name)
		_, e2 := d.A(ctx, name)
		_, e3 := d.AAAA(ctx, name)
		for i, err := range []error{e1, e2, e3} {
			var msg Error
			if (err != nil) != wrong || wrong && !errors.As(err, &msg) {
				t.Errorf("%s, question %d: %v", name, i, err)
			}
		}
	}
}

// Whatever is typed, a name that gets through is a plain host name, reads the same the second time and isn't ours.
func FuzzNormalize(f *testing.F) {
	c := load(f)
	for _, s := range []string{"blog.example.com", "https://A.example.com/x", "a.example.com\n/x", "\u0130.example.com", "a." + c.AppDomain, "x\x00.example.com", "' OR 1=1 --.com"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if host, err := Normalize(c, raw); err == nil {
			again, err := Normalize(c, host)
			if err != nil || again != host || strings.Trim(host, "abcdefghijklmnopqrstuvwxyz0123456789.-") != "" || len(host) > 253 || strings.HasSuffix("."+host, "."+c.AppDomain) {
				t.Fatalf("%q became %q, then %q, %v", raw, host, again, err)
			}
		}
		if label, err := Subdomain(c, raw); err == nil && (!labelRE.MatchString(label) || label != strings.TrimFunc(raw, func(r rune) bool { return !strings.ContainsRune(label, r) })) {
			t.Fatalf("%q became the label %q", raw, label)
		}
	})
}

func TestHostname(t *testing.T) {
	if len(adjectives) < 50 || len(animals) < 50 {
		t.Fatal(len(adjectives), len(animals))
	}
	seen := map[string]bool{}
	for range 2000 {
		h := Hostname()
		if seen[h] || !regexp.MustCompile(`^[a-z]+-[a-z]+-[a-z0-9]{7}$`).MatchString(h) || len(h) > 63 {
			t.Fatal(h)
		}
		seen[h] = true
	}
}
