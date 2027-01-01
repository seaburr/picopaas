// Package reconciler makes the cluster match the database: it deploys apps, notices how they do, enforces their limits on
// data, follows their image tags, and removes what was deleted. Port of app/reconciler.py, app/quota.py, the image watcher
// and app/scheduler.py.
//
// One process at a time does this. It never holds a transaction while it waits for another service, and what it writes about
// an app's state only counts if the app is still in the state it started from (see internal/store/deploys.go).
package reconciler

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"github.com/seaburr/picopaas/server/internal/alerts"
	"github.com/seaburr/picopaas/server/internal/backup"
	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/hubble"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/netsafe"
	"github.com/seaburr/picopaas/server/internal/notify"
	"github.com/seaburr/picopaas/server/internal/objectstore"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/safely"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

const finishedPodAge = time.Hour // pods that ended are kept this long

// Images looks up images; *registry.Client does.
type Images interface {
	Digest(ctx context.Context, ref string, l *registry.Login) (string, error)
	Inspect(ctx context.Context, ref string, l *registry.Login) (registry.Info, error)
}

// JobCluster is what scheduled jobs and runs need of the cluster; *kube.Client has it.
type JobCluster interface {
	Apply(ctx context.Context, objects []any) error
	Delete(ctx context.Context, kind, namespace, name string) error
	UsedLimits(ctx context.Context, namespace string) (kube.Used, error)
	CronJobs(ctx context.Context, namespace string) ([]kube.CronJob, error)
	Jobs(ctx context.Context, namespace string) ([]kube.Job, error)
	JobLogs(ctx context.Context, namespace, job string, tail int) ([]string, error)
}

// Deps are the services the reconciler works with.
type Deps struct {
	Kube      *kube.Client
	Jobs      JobCluster // nil = Kube
	Snapshots Snapshots  // nil = Kube
	Notify    notify.Client
	Databases func(dbadmin.Server) dbadmin.Admin
	Objects   objectstore.Store // nil when the platform has none
	Images    Images
	Runner    backup.Runner                                                // nil = jobs in Kube
	Resolve   func(ctx context.Context, host string) ([]netip.Addr, error) // nil = DNS

	// LastBackup makes the backup that a deleted app's data gets before it goes, and reports whether that is over. nil = Backups
	// does it.
	LastBackup func(ctx context.Context, d *store.Deploy) (done bool, err error)
}

// Reconciler works for one platform.
type Reconciler struct {
	Deps
	cfg    *config.Config
	db     *store.DB
	set    *settings.Settings
	limits *resources.Rules
	box    *fernet.Box
	inside inside

	Backups *backup.Engine

	health   health
	kubelets kube.Kubelets
	watch    *alerts.Watch
	flows    *hubble.Feed
}

// New makes a Reconciler. Nothing runs until Start or Pass.
func New(cfg *config.Config, db *store.DB, box *fernet.Box, d Deps) *Reconciler {
	set := settings.New(db, cfg)
	if d.Jobs == nil {
		d.Jobs = d.Kube
	}
	if d.Snapshots == nil {
		d.Snapshots = d.Kube
	}
	if d.Notify == nil {
		d.Notify = notify.New(netsafe.Dialer{})
	}
	r := &Reconciler{Deps: d, cfg: cfg, db: db, set: set, limits: &resources.Rules{Settings: set, Config: cfg}, box: box}
	r.health.servers = map[int64]*ServerHealth{}
	if d.Kube != nil {
		r.kubelets = d.Kube.Kubelets(cfg.Work.KubeletTLS)
	}
	r.watch = &alerts.Watch{DB: db, Config: cfg, Limits: r.limits}
	r.flows = &hubble.Feed{Counts: alerts.NewFlows(), Relay: hubble.New(cfg.Work.FlowRelay)}
	r.inside.resolve, r.inside.known = d.Resolve, map[string]answer{}
	if d.Resolve == nil {
		r.inside.resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		}
	}
	for _, c := range cfg.Cluster.PrivateCIDRs {
		r.inside.private = append(r.inside.private, netip.MustParsePrefix(c)) // checked by config
	}
	if r.Runner == nil {
		r.Runner = &backup.Cluster{Kube: d.Kube, Config: cfg, Policy: func(ctx context.Context) (manifests.M, bool) {
			return manifests.StoreRule(&cfg.Cluster, r.endpoint(ctx, cfg.Work.BackupEndpoint))
		}}
	}
	r.Backups = &backup.Engine{DB: db, Config: cfg, Settings: set, Limits: r.limits, Box: box, Runner: r.Runner}
	if r.LastBackup == nil {
		r.LastBackup = func(ctx context.Context, d *store.Deploy) (bool, error) { return r.Backups.Final(ctx, d, time.Now()) }
	}
	return r
}

// Settings are the platform's settings as the reconciler sees them. The API shares them, so that a change counts at once.
func (r *Reconciler) Settings() *settings.Settings { return r.set }

func (r *Reconciler) load(ctx context.Context, id int64) (*store.Deploy, error) {
	a, err := store.FindApp(ctx, r.db, "id = ?", id)
	if err != nil || a == nil {
		return nil, err
	}
	d, err := store.Deploys(ctx, r.db, []*store.App{a})
	if err != nil {
		return nil, err
	}
	return d[0], nil
}

// Pass goes over all apps once. One app's problem doesn't stop the others; the error is for what concerns them all.
func (r *Reconciler) Pass(ctx context.Context) error {
	ctx = r.set.Hold(ctx)
	waiting, err := store.Apps(ctx, r.db, "(status IN ('pending', 'deploying') OR (status = 'suspended' AND (status_detail IS NULL OR status_detail != ?))) ORDER BY id", suspended)
	if err != nil {
		return err
	}
	failed, err := store.Apps(ctx, r.db, "status = 'error' AND error_retryable = TRUE ORDER BY id")
	if err != nil {
		return err
	}
	for _, a := range failed {
		if t := a.RetryAt(); !t.Valid || !time.Now().Before(t.Time) {
			waiting = append(waiting, a)
		} else if r.recovered(ctx, a) {
			r.try(ctx, a.ID, "clearing the error", func() error { return r.clear(ctx, a.ID) })
		}
	}
	jobs, err := store.WithJobs(ctx, r.db)
	if err != nil {
		return err
	}
	for _, a := range waiting {
		r.try(ctx, a.ID, "deploying", func() error { return r.deploy(ctx, a.ID, jobs[a.ID]) })
	}
	return errors.Join(r.sweep(ctx, jobs), r.syncAll(ctx), r.builds(ctx), r.remove(ctx), ctx.Err())
}

// builds does for Kaisen's worker what that can't: it brings it the logs of its previews, and ends its runs when it hangs.
func (r *Reconciler) builds(ctx context.Context) error {
	now := time.Now()
	return errors.Join(kaisen.KeepLogs(ctx, r.db, r.box, r.Kube, []string{r.cfg.SecretKey, r.cfg.FernetKey}, now), kaisen.Sweep(ctx, r.db, r.cfg.Patience, now))
}

// try does something for one app. Whatever goes wrong with it, the others get their turn.
func (r *Reconciler) try(ctx context.Context, app int64, doing string, fn func() error) {
	r.note(ctx, app, doing, safely.Do(fn))
}

func (r *Reconciler) note(ctx context.Context, app int64, doing string, err error) {
	if err != nil && ctx.Err() == nil {
		slog.Error("reconciling an app failed", "app", app, "doing", doing, "err", err)
	}
}

// recovered reports that an app whose pods had failed is running well by now, so nobody has to wait for the next try.
func (r *Reconciler) recovered(ctx context.Context, a *store.App) bool {
	if !passing[a.Reason.String] || !a.Render.Valid {
		return false
	}
	s, err := r.Kube.Status(ctx, manifests.Name(a.ID))
	if err != nil {
		slog.Warn("could not see whether an app recovered", "app", a.ID, "err", err)
	}
	return err == nil && s == "running"
}

func (r *Reconciler) clear(ctx context.Context, id int64) error {
	d, err := r.load(ctx, id)
	if err != nil || d == nil || d.Status != "error" {
		return err
	}
	return r.running(ctx, d, "error")
}

// succeed sets the fields of an app that runs, or sleeps, as it should.
func succeed(a *store.App, status string) {
	a.Status, a.Detail, a.Reason, a.DeployingSince = status, sql.NullString{}, sql.NullString{}, store.Time{}
	a.ErrorCount, a.LastAttempt, a.Retryable = 0, store.Time{}, true
}

func (r *Reconciler) running(ctx context.Context, d *store.Deploy, was string) error {
	succeed(d.App, "running")
	if ok, err := store.SaveState(ctx, r.db, d.App, was); err != nil || !ok {
		return err
	}
	return r.db.Running(ctx, d)
}

// fail stores why an app doesn't run. A suspended one stays suspended and is tried again.
func (r *Reconciler) fail(ctx context.Context, d *store.Deploy, key string, retry bool) error {
	was := d.Status
	if was == "suspended" {
		d.Detail = sql.NullString{}
		_, err := store.SaveState(ctx, r.db, d.App, was)
		return err
	}
	r.setProblem(ctx, d.App, key)
	d.Retryable = retry
	_, err := r.db.FailDeploy(ctx, d.App, was)
	return err
}

func (r *Reconciler) setProblem(ctx context.Context, a *store.App, key string) {
	p := problems[key]
	a.Status, a.Detail, a.Reason, a.DeployingSince = "error", text(fill(p.message, a, r.limits.Effective(ctx, a), 0)), text(p.reason), store.Time{}
	a.ErrorCount, a.LastAttempt, a.Retryable = a.ErrorCount+1, store.Now(), true
}

func (r *Reconciler) server(s *store.DBServer) (dbadmin.Admin, error) {
	password, err := r.box.Decrypt(s.Token)
	if err != nil {
		return nil, errors.New("the administrator's password of the database server can't be read")
	}
	return r.Databases(dbadmin.Server{Engine: s.Engine, Host: s.Host, Port: s.Port, User: s.User, Password: password, CA: s.CA.String, Flavor: s.Flavor}), nil
}

// provision creates the database and the bucket that an app wants and doesn't have. It returns what failed, if anything.
func (r *Reconciler) provision(ctx context.Context, d *store.Deploy) (problem string, err error) {
	ctx = context.WithoutCancel(ctx) // stopping between making something and noting it would lose it
	if d.WantDB && d.Database == nil {
		s, err := store.RoomiestServer(ctx, r.db, d.Engine)
		if err != nil {
			return "", err
		}
		if s == nil {
			return "db_capacity", nil
		}
		admin, err := r.server(s)
		var password string
		if err == nil {
			password, err = admin.Create(ctx, d.ID)
		}
		if err != nil {
			slog.Warn("creating a database failed", "app", d.ID, "err", err)
			return "db_failed", nil
		}
		token, err := r.box.Encrypt(password)
		if err != nil {
			return "", err
		}
		d.Database = &store.Database{AppID: d.ID, Name: dbadmin.Name(d.ID), User: dbadmin.Name(d.ID), Token: token, Server: *s}
		if err := store.AddDatabase(ctx, r.db, d.Database); err != nil {
			return "", err
		}
	}
	if d.WantStorage && d.Bucket == nil {
		if r.Objects == nil {
			return "storage_failed", nil
		}
		c, err := r.Objects.Create(ctx, d.ID)
		if err != nil {
			slog.Warn("creating a bucket failed", "app", d.ID, "err", err)
			return "storage_failed", nil
		}
		token, err := r.box.Encrypt(c.Secret)
		if err != nil {
			return "", err
		}
		d.Bucket = &store.Bucket{AppID: d.ID, Name: c.Bucket, Endpoint: c.Endpoint, Region: c.Region, KeyID: c.KeyID, Token: token}
		if err := store.AddBucket(ctx, r.db, d.Bucket); err != nil {
			return "", err
		}
	}
	return "", nil
}

// deploy brings an app that waits, or whose deploy is under way, into the cluster.
func (r *Reconciler) deploy(ctx context.Context, id int64, jobs bool) error {
	d, err := r.load(ctx, id)
	if err != nil || d == nil {
		return err
	}
	switch problem, err := r.provision(ctx, d); {
	case err != nil:
		return err
	case problem != "":
		return r.fail(ctx, d, problem, true)
	}
	if d.Status != "suspended" && !d.Sleeping {
		// First the state, then the read that the deploy is made from: any later edit sets the app back to pending, and then
		// nothing that is stored below counts.
		was := d.Status
		if was != "deploying" {
			d.Status, d.DeployingSince = "deploying", store.Now()
		}
		if d.Reason = (sql.NullString{}); d.Detail.String != store.RolledBack {
			d.Detail = sql.NullString{}
		}
		if ok, err := store.SaveState(ctx, r.db, d.App, was); err != nil || !ok {
			return err
		}
		if d, err = r.load(ctx, id); err != nil || d == nil || d.Status != "deploying" || d.Sleeping {
			return err
		}
	}
	return r.apply(ctx, d, jobs, false, false)
}

// apply renders an app and applies it. When nothing changed, a sweep leaves it alone, unless force is set.
func (r *Reconciler) apply(ctx context.Context, d *store.Deploy, jobs, sweep, force bool) error {
	was, name := d.Status, manifests.Name(d.ID)
	want, err := r.want(ctx, d, jobs)
	switch {
	case errors.Is(err, ErrUnreadable):
		// Tried again: while the platform's key changes, a process with the old one may be the one that reconciles.
		slog.Warn("an app's stored secrets can't be read", "app", d.ID)
		return r.fail(ctx, d, "unreadable_secrets", true)
	case err != nil && sweep:
		return nil
	case err != nil:
		return r.fail(ctx, d, "env_invalid", false)
	}
	objects := manifests.Render(r.cfg, want)
	hash, err := manifests.Hash(r.cfg.SecretKey, objects)
	if err != nil {
		return err
	}
	if sweep && !force && d.Render.String == hash {
		return nil
	}
	used, err := r.Kube.UsedLimits(ctx, name)
	if err != nil {
		slog.Warn("reading what an app's pods may use failed", "app", d.ID, "err", err)
	} else if u := manifests.Used(used); want.Widen(u) { // the next sweep takes the extra room away again
		want.Used = u
		objects = manifests.Render(r.cfg, want)
		if hash, err = manifests.Hash(r.cfg.SecretKey, objects); err != nil {
			return err
		}
		if sweep && !force && d.Render.String == hash {
			return nil
		}
	}

	status, err := r.sync(ctx, d, want, objects)
	if err != nil {
		slog.Warn("applying an app failed", "app", d.ID, "err", err)
		if sweep {
			return nil // as it was; the next sweep tries again
		}
		return r.fail(ctx, d, "deploy_failed", true)
	}
	d.Render = text(hash)
	code, broken := cutError(status)
	if code == "image_pull" && want.Private {
		code = "image_pull_login"
	}
	switch {
	case want.Suspended:
		d.Detail = text(suspended)
	case d.Sleeping:
		succeed(d.App, "sleeping")
	case broken:
		if ok, err := r.db.RollBack(ctx, d, was); err != nil || ok {
			return err
		}
		r.setProblem(ctx, d.App, code)
	case status == "deploying" && d.DeployingSince.Valid && time.Since(d.DeployingSince.Time) > deployTimeout:
		if ok, err := r.db.RollBack(ctx, d, was); err != nil || ok {
			return err
		}
		return r.fail(ctx, d, r.late(ctx, d), true)
	case status == "deploying":
		if d.Status, d.Reason = status, (sql.NullString{}); d.Detail.String != store.RolledBack {
			d.Detail = sql.NullString{}
		}
		if !d.DeployingSince.Valid {
			d.DeployingSince = store.Now()
		}
	default:
		return r.running(ctx, d, was)
	}
	_, err = store.SaveState(ctx, r.db, d.App, was)
	return err
}

func cutError(status string) (key string, broken bool) {
	const prefix = "error: "
	if len(status) < len(prefix) || status[:len(prefix)] != prefix {
		return "", false
	}
	if key = status[len(prefix):]; problems[key] == (problem{}) {
		key = "replica_failure"
	}
	return key, true
}

// late is the problem of an app that isn't ready in time.
func (r *Reconciler) late(ctx context.Context, d *store.Deploy) string {
	hint, err := r.Kube.PendingHint(ctx, manifests.Name(d.ID))
	if err != nil {
		hint = "none"
	}
	if hint == "not_ready" && d.HealthCheck {
		hint = "not_ready_health"
	}
	return "timeout_" + hint
}

// sync applies an app's objects, removes the ones it no longer has, and returns how the app does.
func (r *Reconciler) sync(ctx context.Context, d *store.Deploy, want *manifests.App, objects []any) (string, error) {
	name := manifests.Name(d.ID)
	if err := r.Kube.Apply(ctx, objects); err != nil {
		return "", err
	}
	for _, x := range []struct {
		gone       bool
		kind, name string
	}{
		{want.Suspended, "Ingress", name},
		{want.Suspended || want.CustomHost == "", "Ingress", manifests.CustomIngress(d.ID)}, // its certificate goes with it
		{want.DBCA == "", "Secret", manifests.CASecret(d.ID)},
		{!want.Private, "Secret", manifests.PullSecret(d.ID)},
		{want.Replicas <= 1, "NetworkPolicy", manifests.SameNamespacePolicy},
	} {
		if x.gone {
			if err := r.Kube.Delete(ctx, x.kind, name, x.name); err != nil {
				return "", err
			}
		}
	}
	status, err := r.Kube.Status(ctx, name)
	if err == nil && want.Volume != nil {
		r.volumePhase(ctx, d.App)
	}
	return status, err
}

func (r *Reconciler) volumePhase(ctx context.Context, a *store.App) {
	phase, err := r.Kube.VolumePhase(ctx, manifests.Name(a.ID), manifests.Claim(a.ID))
	if err != nil {
		slog.Warn("reading the state of a volume failed", "app", a.ID, "err", err)
		return
	}
	if p := text(phase); p != a.VolumePhase {
		a.VolumePhase = p
		r.note(ctx, a.ID, "noting the volume's state", store.VolumeIs(ctx, r.db, a.ID, p))
	}
}

// sweep looks after the apps that run or sleep: it applies what the platform renders differently by now, restores what is
// missing, and notes what happened to their pods.
func (r *Reconciler) sweep(ctx context.Context, jobs map[int64]bool) error {
	apps, err := store.Apps(ctx, r.db, "status IN ('running', 'sleeping') ORDER BY id")
	if err != nil || len(apps) == 0 {
		return err
	}
	all, err := store.Deploys(ctx, r.db, apps)
	if err != nil {
		return err
	}
	there, err := r.Kube.AppNamespaces(ctx)
	if err != nil {
		slog.Warn("listing the namespaces failed", "err", err)
	}
	for _, d := range all {
		// without its namespace, in a new cluster for example, an app needs everything again
		r.try(ctx, d.ID, "sweeping", func() error { return r.look(ctx, d, jobs[d.ID], err == nil && !there[manifests.Name(d.ID)]) })
	}
	for _, d := range all {
		if r.volume(d.App) != nil && d.VolumePhase.String != "Bound" { // that takes until the first pod is placed
			r.volumePhase(ctx, d.App)
		}
	}
	r.events(ctx, apps)
	return nil
}

func (r *Reconciler) look(ctx context.Context, d *store.Deploy, jobs, force bool) error {
	r.connections(ctx, d)
	if problem, err := r.provision(ctx, d); err != nil {
		return err
	} else if problem != "" {
		return r.fail(ctx, d, problem, true)
	}
	if err := r.apply(ctx, d, jobs, true, force); err != nil || d.Status != "running" {
		return err
	}
	return r.db.Running(ctx, d) // its digest may have become known only now
}

// SetConnections gives an app's database user the connection limit that the app has now.
func (r *Reconciler) SetConnections(ctx context.Context, id int64) error {
	d, err := r.load(ctx, id)
	if err == nil && d != nil {
		r.connections(ctx, d)
	}
	return err
}

// connections sets the connection limit of an app's database user when it isn't what it should be: after the user was
// created, and after the limit was changed.
func (r *Reconciler) connections(ctx context.Context, d *store.Deploy) {
	b, limit := d.Database, r.limits.Effective(ctx, d.App).DBConnections
	if b == nil || !d.WantDB || b.Limit.Valid && b.Limit.Int64 == limit {
		return
	}
	admin, err := r.server(&b.Server)
	if err == nil {
		err = admin.SetConnections(ctx, d.ID, limit)
	}
	if err == nil {
		err = store.ConnectionsSet(ctx, r.db, d.ID, limit)
	}
	if err != nil {
		slog.Warn("setting a connection limit failed", "app", d.ID, "err", err)
	}
}

func (r *Reconciler) events(ctx context.Context, apps []*store.App) {
	seen, err := r.Kube.Restarts(ctx)
	if err != nil {
		slog.Warn("reading what happened to the apps failed", "err", err)
		return
	}
	var ids []int64
	for _, a := range apps {
		if len(seen[manifests.Name(a.ID)]) > 0 {
			ids = append(ids, a.ID)
		}
	}
	known, err := store.EventKeys(ctx, r.db, ids)
	ok := err == nil
	r.note(ctx, 0, "reading events", err)
	for _, a := range apps {
		var found []store.Happened
		for _, e := range seen[manifests.Name(a.ID)] {
			found = append(found, store.Happened{At: store.At(e.At), Kind: e.Kind, Key: e.Key, Message: fill(happened[e.Kind], a, r.limits.Effective(ctx, a), e.ExitCode)})
		}
		if ok && len(found) > 0 {
			if err := r.db.AddEvents(ctx, a.ID, known[a.ID], found); err != nil {
				r.note(ctx, a.ID, "storing events", err)
				ok = false
			}
		}
	}
	if ok { // the pods are where the events come from
		if _, err := r.Kube.DeleteFinishedPods(ctx, finishedPodAge); err != nil {
			slog.Warn("removing finished pods failed", "err", err)
		}
	}
}

// remove deletes what belongs to deleted apps. What fails is tried again by the next pass.
func (r *Reconciler) remove(ctx context.Context) error {
	apps, err := store.AnyApps(ctx, r.db, "deleted_at IS NOT NULL AND status != 'deleted' ORDER BY id")
	if err != nil || len(apps) == 0 {
		return err
	}
	all, err := store.Deploys(ctx, r.db, apps)
	if err != nil {
		return err
	}
	for _, d := range all {
		r.try(ctx, d.ID, "deleting", func() error { return r.delete(ctx, d) })
	}
	return nil
}

func (r *Reconciler) delete(ctx context.Context, d *store.Deploy) error {
	if done, err := r.LastBackup(ctx, d); err != nil {
		slog.Error("the last backup of a deleted app failed; deleting it without", "app", d.ID, "err", err)
	} else if !done {
		return nil
	}
	failed := []error{r.Kube.DeleteNamespace(ctx, manifests.Name(d.ID))}
	if d.Database != nil {
		admin, err := r.server(&d.Database.Server)
		if err == nil {
			err = admin.Drop(ctx, d.ID)
		}
		if err == nil {
			err = store.ForgetDatabase(ctx, r.db, d.ID)
		}
		failed = append(failed, err)
	}
	if d.Bucket != nil {
		err := errNoStore
		if r.Objects != nil {
			err = r.Objects.Delete(ctx, d.ID)
		}
		if err == nil {
			err = store.ForgetBucket(ctx, r.db, d.ID)
		}
		failed = append(failed, err)
	}
	if err := errors.Join(failed...); err != nil {
		return err
	}
	return store.Gone(ctx, r.db, d.ID)
}
