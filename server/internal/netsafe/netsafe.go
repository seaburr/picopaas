// Package netsafe connects to addresses that a user chose, without letting them reach the platform's own network. Port of
// the address rules in app/notifications.py and app/providers/registry.py.
package netsafe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"time"
)

// ErrNotPublic is returned for a name with an address that isn't on the public internet.
var ErrNotPublic = errors.New("the address is not public")

func prefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// What Python's ipaddress calls private, shared, multicast or reserved, and three ranges that lead back to private IPv4
// addresses. The exceptions are public parts of those ranges.
var (
	private = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
		"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8")
	exceptions = prefixes("192.0.0.9/32", "192.0.0.10/32", "2001:1::1/128", "2001:1::2/128", "2001:3::/32", "2001:4:112::/48", "2001:20::/28", "2001:30::/28")
)

// Public reports whether ip is a unicast address on the public internet.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	in := func(p netip.Prefix) bool { return p.Contains(ip) }
	return ip.IsValid() && (!slices.ContainsFunc(private, in) || slices.ContainsFunc(exceptions, in))
}

// Dialer connects to public addresses only. It looks a name up once and connects to what it checked, so a name that
// changes in between leads nowhere. The zero value uses the system's resolver; tests replace the two parts.
type Dialer struct {
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	Connect func(ctx context.Context, network, addr string) (net.Conn, error)
}

// DialContext refuses a name when any of its addresses isn't public.
func (d *Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	resolve, connect := d.Resolve, d.Connect
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if connect == nil {
		connect = (&net.Dialer{}).DialContext
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 || slices.ContainsFunc(ips, func(ip netip.Addr) bool { return !Public(ip) }) {
		return nil, ErrNotPublic
	}
	var failed error
	for _, ip := range ips {
		c, err := connect(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return c, nil
		}
		failed = errors.Join(failed, err)
	}
	return nil, failed
}

// Client makes HTTP requests through d. It doesn't follow redirects and ignores the proxy variables: a proxy would look the
// name up itself.
func (d *Dialer) Client(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DialContext: d.DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: timeout, MaxIdleConns: 20,
			IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10},
	}
}
