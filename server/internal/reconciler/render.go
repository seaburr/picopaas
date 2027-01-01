package reconciler

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/spec"
	"github.com/seaburr/picopaas/server/internal/store"
)

var (
	ErrUnreadable = errors.New("stored secrets can't be read")
	pemRE         = regexp.MustCompile(`(?s)-----BEGIN CERTIFICATE-----(.*?)-----END CERTIFICATE-----`)
)

// URL is where an app answers: its own verified domain, else the subdomain an administrator gave it, else its hostname.
func URL(c *config.Config, a *store.App) string {
	switch {
	case a.Domain.String != "" && a.DomainStatus.String == "active":
		return "https://" + a.Domain.String
	case a.Label.String != "":
		return "https://" + a.Label.String + "." + c.AppDomain
	}
	return "https://" + a.Hostname + "." + c.AppDomain
}

// quote encodes all but unreserved characters, as a URL's user and password need it.
func quote(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

func databaseURL(d *store.Database, password string) string {
	at := "@" + d.Server.Host + ":" + strconv.FormatInt(d.Server.Port, 10) + "/" + d.Name
	if d.Server.Engine != "pg" {
		return "mysql://" + d.User + ":" + password + at
	}
	if d.Server.CA.String != "" {
		at += "?sslmode=require"
	}
	return "postgres://" + quote(d.User) + ":" + quote(password) + at
}

// certificateBody is the first certificate of a PEM without its armour, on one line: some apps want it like that.
func certificateBody(pem string) string {
	m := pemRE.FindStringSubmatch(pem)
	if m == nil {
		return ""
	}
	return strings.Join(strings.Fields(m[1]), "")
}

func withScheme(endpoint string) string {
	if endpoint != "" && !strings.Contains(endpoint, "://") { // old rows
		return "https://" + endpoint
	}
	return endpoint
}

// references are the values that an app's env vars can refer to. With an error, those that can't be read are missing.
func (r *Reconciler) references(d *store.Deploy) (out map[string]string, err error) {
	u := URL(r.cfg, d.App)
	out = map[string]string{"app.url": u, "app.host": strings.TrimPrefix(u, "https://")}
	add := func(of, token string, values func(secret string) map[string]string) {
		secret, bad := r.box.Decrypt(token)
		if bad != nil {
			err = ErrUnreadable
			return
		}
		for k, v := range values(secret) {
			out[of+k] = v
		}
	}
	if b := d.Database; b != nil && d.WantDB {
		add("db.", b.Token, func(password string) map[string]string {
			ca, file, tls := b.Server.CA.String, "", "off"
			if ca != "" {
				file, tls = config.DBCAMountDir+"/"+config.DBCAFileName, "required"
			}
			return map[string]string{"host": b.Server.Host, "port": strconv.FormatInt(b.Server.Port, 10), "name": b.Name, "user": b.User, "password": password,
				"url": databaseURL(b, password), "ca_cert": ca, "ca_cert_body": certificateBody(ca), "ca_file": file, "tls": tls}
		})
	}
	if b := d.Bucket; b != nil && d.WantStorage {
		add("storage.", b.Token, func(secret string) map[string]string {
			return map[string]string{"endpoint": withScheme(b.Endpoint), "region": b.Region, "bucket": b.Name, "access_key": b.KeyID, "secret_key": secret}
		})
	}
	return out, err
}

// environment is what the app's containers get.
func (r *Reconciler) environment(d *store.Deploy) (map[string]string, error) {
	known, err := r.references(d)
	if err != nil {
		return nil, err
	}
	out, bad := map[string]string{}, error(nil)
	for _, e := range d.Env {
		v, err := r.box.Decrypt(e.Token)
		if err != nil {
			return nil, ErrUnreadable // whatever is wrong with the others
		}
		if out[e.Key], err = spec.Resolve(v, known); err != nil {
			bad = err
		}
	}
	return out, bad
}

// volume is the app's volume, if the platform has volumes at all. One that exists already is left alone when they are off.
func (r *Reconciler) volume(a *store.App) *manifests.Volume {
	if !r.cfg.VolumesEnabled || !a.VolumeGi.Valid {
		return nil
	}
	return &manifests.Volume{SizeGi: a.VolumeGi.Int64, Mount: cmp.Or(a.VolumeMount.String, config.VolumeDefaultMount)}
}

// want is the state the cluster should have for an app.
func (r *Reconciler) want(ctx context.Context, d *store.Deploy, jobs bool) (*manifests.App, error) {
	env, err := r.environment(d)
	if err != nil {
		return nil, err
	}
	out := &manifests.App{ID: d.ID, Hostname: d.Hostname, PlatformLabel: d.Label.String, Image: registry.Pin(d.Image, d.Digest.String), ImageRef: d.Image, Port: d.Port,
		Env: env, Limits: r.limits.Effective(ctx, d.App), RunAs: d.RunAs, RestartNonce: d.RestartNonce.String, SensitivePaths: d.SensitivePaths,
		Suspended: d.Status == "suspended", Volume: r.volume(d.App), JobPod: jobs}
	login, err := r.login(d.Image, d.Logins)
	if err != nil {
		return nil, err
	}
	if login != nil {
		out.Private = true
		if out.PullConfig, err = registry.PullConfig(registry.Host(d.Image), login); err != nil {
			return nil, err
		}
	}
	if d.DomainStatus.String == "active" {
		out.CustomHost = d.Domain.String
	}
	if d.HealthCheck {
		out.Health = &manifests.Health{Path: d.HealthPath, Timeout: d.HealthTimeout.Int64}
	}
	if !out.Suspended && !d.Sleeping {
		if out.Replicas = max(1, d.Replicas); out.Volume != nil {
			out.Replicas = 1 // a volume can only be in one place
		}
	}
	if b := d.Database; b != nil && d.WantDB {
		out.Engine, out.DBPort, out.DBCA = b.Server.Engine, b.Server.Port, b.Server.CA.String
	}
	if b := d.Bucket; b != nil && d.WantStorage {
		out.Storage = r.endpoint(ctx, withScheme(b.Endpoint))
	}
	if out.Volume != nil && r.cfg.Work.VolumeBackups {
		out.Backup = r.endpoint(ctx, r.cfg.Work.BackupEndpoint)
	}
	return out, nil
}

// endpoint is what apps' network policies need to know about an object store.
func (r *Reconciler) endpoint(ctx context.Context, address string) *manifests.Endpoint {
	out := &manifests.Endpoint{Port: 443}
	u, err := url.Parse(withScheme(address))
	if err != nil {
		return out
	}
	if n, err := strconv.ParseInt(u.Port(), 10, 64); err == nil && n > 0 {
		out.Port = n
	} else if u.Scheme == "http" {
		out.Port = 80
	}
	if !r.cfg.Cluster.ObjectStore.InCluster {
		out.IPs = r.inside.lookup(ctx, u.Hostname())
	}
	return out
}

const addressesFor = 5 * time.Minute

type answer struct {
	at  time.Time
	ips []string
}

// inside finds the addresses of an object store within the platform's network. From there DigitalOcean's names lead to
// private addresses, which apps may not reach otherwise.
type inside struct {
	private []netip.Prefix
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)

	mu    sync.Mutex // apps and backups are looked after at the same time
	known map[string]answer
}

func (i *inside) lookup(ctx context.Context, host string) []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	old, ok := i.known[host]
	if host == "" || ok && time.Since(old.at) < addressesFor {
		return old.ips
	}
	all, err := i.resolve(ctx, host)
	if err != nil {
		slog.Warn("the object store's name doesn't resolve", "host", host, "err", err)
		return old.ips // rather than taking the rule away
	}
	now := answer{at: time.Now()}
	for _, a := range all {
		if a = a.Unmap(); slices.ContainsFunc(i.private, func(p netip.Prefix) bool { return p.Contains(a) }) {
			now.ips = append(now.ips, a.String())
		}
	}
	slices.Sort(now.ips)
	now.ips = slices.Compact(now.ips)
	i.known[host] = now
	return now.ips
}

func text(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
