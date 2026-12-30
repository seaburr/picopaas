package reconciler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/objectstore"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Services connects to what the configuration names. Images is left to the caller.
func Services(c *config.Config, getenv func(string) string) (d Deps, err error) {
	w := &c.Work
	if d.Kube = kube.New(strings.TrimRight(w.KubeURL, "/")); w.KubeURL == "" {
		if d.Kube, err = kube.InCluster(getenv); err != nil {
			if w.Reconciler {
				return d, err
			}
			slog.Warn("there is no cluster to ask about the apps", "err", err) // enough for work on the API and the pages
			d.Kube = kube.Missing(err)
		}
	}
	d.Databases = dbadmin.Options{Procedures: w.MySQLProcedures, MySQLCA: w.MySQLCA, MySQLConnections: c.DBConnections, PGConnections: c.PGConnections,
		PGStatementMillis: w.PGStatementMillis, PGIdleMillis: w.PGIdleMillis}.For
	s := &w.Storage
	switch {
	case !c.StorageConfigured:
		slog.Warn("the platform has no object store; apps that want a bucket will fail")
	case c.CloudProvider == "generic":
		d.Objects = objectstore.NewGarage(s.AdminURL, s.AdminToken, s.Endpoint, s.Region, s.KeyID, s.Secret)
	default:
		d.Objects = objectstore.NewSpaces(s.Region, s.Token, s.KeyID, s.Secret)
	}
	return d, nil
}

// Prepare is what a start does before anything else: it encrypts the stored secrets with the current key, and stores what the
// environment says about the platform's own database servers.
func (r *Reconciler) Prepare(ctx context.Context, getenv func(string) string) error {
	renewed, unreadable, err := r.db.Reencrypt(ctx, func(token string) (string, error) {
		if old, err := r.box.NeedsRotation(token); err != nil || !old {
			return token, err
		}
		plain, err := r.box.Decrypt(token)
		if err != nil {
			return "", err
		}
		return r.box.Encrypt(plain)
	})
	if renewed+unreadable > 0 || err != nil { // it isn't worth refusing to start
		slog.Warn("encrypted the stored secrets again", "renewed", renewed, "unreadable", unreadable, "err", err)
	}
	return errors.Join(r.syncServer(ctx, getenv, "BOOTSTRAP_DB", store.DBServer{Name: "primary", Engine: "mysql", Port: 3306, Room: 25}, "MYSQL_SSL_CA"),
		r.syncServer(ctx, getenv, "BOOTSTRAP_PG", store.DBServer{Name: "primary-pg", Engine: "pg", Port: 25060, Room: 10}, "BOOTSTRAP_PG_CA"))
}

func (r *Reconciler) syncServer(ctx context.Context, getenv func(string) string, prefix string, s store.DBServer, ca string) (err error) {
	password := getenv(prefix + "_PASSWORD")
	if s.Host, s.User = getenv(prefix+"_HOST"), getenv(prefix+"_USER"); s.Host == "" || s.User == "" || password == "" {
		return nil
	}
	if p := getenv(prefix + "_PORT"); p != "" {
		if s.Port, err = strconv.ParseInt(p, 10, 32); err != nil {
			return fmt.Errorf("%s_PORT must be a port (got %q)", prefix, p)
		}
	}
	flavor := getenv(prefix + "_FLAVOR")
	if s.Flavor = strings.TrimSpace(cmp.Or(flavor, dbadmin.Flavors[0])); !slices.Contains(dbadmin.Flavors, s.Flavor) {
		return fmt.Errorf("%s_FLAVOR must be one of %s (got %q)", prefix, strings.Join(dbadmin.Flavors, ", "), s.Flavor)
	}
	if path := getenv(ca); path != "" {
		if pem, err := os.ReadFile(path); err != nil {
			slog.Warn("the CA of a database server can't be read", "variable", ca, "err", err)
		} else if t := strings.TrimSpace(string(pem)); t != "" {
			s.CA = text(t + "\n")
		}
	}
	if s.Token, err = r.box.Encrypt(password); err != nil {
		return err
	}
	return r.db.SyncDBServer(ctx, s, flavor != "", func(token string) bool { p, err := r.box.Decrypt(token); return err == nil && p == password })
}
