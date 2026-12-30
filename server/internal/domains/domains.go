// Package domains has the rules for the addresses of an app: its own domain, which its owner has to prove they control, and
// the fixed subdomain an administrator can give it. Port of app/custom_domains.py, app/cloudflare_ips.py and part of
// app/naming.py.
package domains

import (
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyval"
)

// Error is a message for the person who typed the domain.
type Error string

func (e Error) Error() string { return string(e) }

var labelRE, topRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`), regexp.MustCompile(`^[a-z]{2,63}$`)

func isHost(s string) bool {
	labels := strings.Split(s, ".")
	return len(s) <= 253 && len(labels) > 1 && topRE.MatchString(labels[len(labels)-1]) &&
		!slices.ContainsFunc(labels, func(l string) bool { return !labelRE.MatchString(l) })
}

// Normalize reads a domain the way people type it, with a scheme or a path, and refuses the platform's own.
func Normalize(c *config.Config, raw string) (string, error) {
	// Python lowercases the dotted capital I to two characters and Go to a plain i, which would make another domain of it.
	host := strings.ToLower(strings.ReplaceAll(pyval.Strip(raw), "\u0130", "i\u0307"))
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	host, _, _ = strings.Cut(host, "/")
	host = strings.TrimRight(host, ".")
	switch {
	case !isHost(host):
		return "", Error("Enter a valid domain, for example blog.example.com.")
	case host == c.AppDomain || strings.HasSuffix(host, "."+c.AppDomain):
		return "", Error("That's a " + c.AppDomain + " address — a custom domain must be your own domain.")
	case host == c.CNAMETarget:
		return "", Error("That's the platform's own hostname.")
	}
	return host, nil
}

var reserved = []string{"platform", "picopaas", "lb", "www", "api", "app", "apps", "admin", "mail", "smtp", "ns", "ns1", "ns2"}

// Subdomain checks a fixed label under the platform's domain. Capitals are refused, not changed.
func Subdomain(c *config.Config, raw string) (string, error) {
	label := pyval.Strip(raw)
	full := label + "." + strings.ToLower(c.AppDomain)
	switch {
	case !labelRE.MatchString(label):
		return "", Error("Use a single lowercase label (letters, digits, hyphens; 1-63 chars; no leading/trailing hyphen), e.g. blog.")
	case strings.HasPrefix(label, "xn--"):
		return "", Error("Punycode (xn--) labels are not allowed.")
	case slices.Contains(reserved, label):
		return "", Error("'" + label + "' is reserved.")
	case full == c.PlatformHost, full == c.ApexHost, full == strings.ToLower(c.CNAMETarget), slices.Contains(c.LegacyHosts, full):
		return "", Error("'" + label + "' collides with a platform hostname.")
	}
	return label, nil
}

// Challenge is the name of the TXT record that proves ownership of host.
func Challenge(c *config.Config, host string) string { return c.ChallengeLabel + "." + host }

// Lookup answers DNS questions. A name without such records is an empty answer, not an error.
type Lookup interface {
	TXT(ctx context.Context, name string) ([]string, error)
	A(ctx context.Context, name string) ([]netip.Addr, error)
	AAAA(ctx context.Context, name string) ([]netip.Addr, error)
}

// DNS asks the system's resolver.
type DNS struct{ Resolver *net.Resolver }

const dnsTimeout = 5 * time.Second

func ask[T any](ctx context.Context, name string, fn func(context.Context, string) ([]T, error)) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	out, err := fn(ctx, name+".") // the dot keeps the resolver from trying its own search domains
	var de *net.DNSError
	switch {
	case errors.As(err, &de) && de.IsNotFound:
		return nil, nil
	case err != nil:
		return nil, Error("Couldn't read DNS for " + name + " (try again in a minute).")
	}
	return out, nil
}

// TXT returns the text records of name.
func (d DNS) TXT(ctx context.Context, name string) ([]string, error) {
	return ask(ctx, name, d.Resolver.LookupTXT)
}

// A returns the IPv4 addresses of name.
func (d DNS) A(ctx context.Context, name string) ([]netip.Addr, error) {
	return ask(ctx, name, func(ctx context.Context, name string) ([]netip.Addr, error) {
		as, err := d.Resolver.LookupNetIP(ctx, "ip4", name)
		for i := range as { // the resolver may wrap them as IPv6
			as[i] = as[i].Unmap()
		}
		return as, err
	})
}

// AAAA returns the IPv6 addresses of name.
func (d DNS) AAAA(ctx context.Context, name string) ([]netip.Addr, error) {
	return ask(ctx, name, func(ctx context.Context, name string) ([]netip.Addr, error) {
		return d.Resolver.LookupNetIP(ctx, "ip6", name)
	})
}

//go:embed cloudflare.txt
var cloudflareTXT string

var cloudflare = func() (out []netip.Prefix) {
	for l := range strings.Lines(cloudflareTXT) {
		out = append(out, netip.MustParsePrefix(strings.TrimSpace(l)))
	}
	return out
}()

func isCloudflare(a netip.Addr) bool {
	return slices.ContainsFunc(cloudflare, func(p netip.Prefix) bool { return p.Contains(a) })
}

func all(ctx context.Context, l Lookup, name string) ([]netip.Addr, error) {
	v4, err := l.A(ctx, name)
	if err != nil {
		return nil, err
	}
	v6, err := l.AAAA(ctx, name)
	return append(v4, v6...), err
}

// Verify checks that whoever set the domain controls it (the TXT record) and that it leads to the platform. mode is
// "direct", or "cloudflare" when every address of it is Cloudflare's proxy. An Error says what is missing.
func Verify(ctx context.Context, c *config.Config, l Lookup, host, token string) (mode string, err error) {
	if pyval.Strip(token) == "" { // an empty record must never match
		return "", Error("This domain has no ownership token yet. Set the domain again to get one.")
	}
	record := Challenge(c, host)
	values, err := l.TXT(ctx, record)
	if err != nil {
		return "", err
	}
	if !slices.Contains(values, token) {
		if !slices.ContainsFunc(values, func(v string) bool { return pyval.Strip(v) != "" }) {
			return "", Error("The ownership record isn't visible yet. Add a TXT record at " + record + " with the token shown, then try again (DNS can take a few minutes).")
		}
		return "", Error("The TXT record at " + record + " doesn't match the expected token.")
	}
	ours, err := all(ctx, l, c.CNAMETarget)
	if err != nil {
		return "", err
	}
	theirs, err := all(ctx, l, host)
	switch {
	case err != nil:
		return "", err
	case len(theirs) == 0:
		return "", Error(fmt.Sprintf("%s doesn't resolve yet. Add a CNAME from %s to %s (or point it at the platform LB), then try again.", host, host, c.CNAMETarget))
	case slices.ContainsFunc(theirs, func(a netip.Addr) bool { return slices.Contains(ours, a) }):
		return "direct", nil
	case !slices.ContainsFunc(theirs, func(a netip.Addr) bool { return !isCloudflare(a) }): // one address elsewhere fails it
		return "cloudflare", nil
	case len(ours) == 0:
		return "", Error("We couldn't check the platform's address right now, so the domain can't be verified yet. Try again in a minute.")
	}
	return "", Error(fmt.Sprintf("%s resolves, but not to the platform. Point it at %s with a CNAME and try again. "+
		"Records proxied by Cloudflare are accepted; other proxies and CDNs are not.", host, c.CNAMETarget))
}

//go:embed adjectives.txt
var adjectivesTXT string

//go:embed animals.txt
var animalsTXT string

var adjectives, animals = strings.Fields(adjectivesTXT), strings.Fields(animalsTXT)

func pick(n int) int {
	i, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic(err) // crypto/rand's reader never fails
	}
	return int(i.Int64())
}

// Hostname makes up a name for an app, such as clever-robin-a1b2c3d. The caller checks that it is free.
func Hostname() string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	suffix := make([]byte, 7)
	for i := range suffix {
		suffix[i] = letters[pick(len(letters))]
	}
	return adjectives[pick(len(adjectives))] + "-" + animals[pick(len(animals))] + "-" + string(suffix)
}
