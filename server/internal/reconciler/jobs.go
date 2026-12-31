package reconciler

import (
	"context"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/alerts"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	lockName    = "picopaas-reconciler"
	passEvery   = 15 * time.Second
	purgeEvery  = 24 * time.Hour
	imagesAfter = time.Minute // so a deploy of the platform settles first
	purgeAfter  = 5 * time.Minute

	noticesAfter = 40 * time.Second
	noticesEvery = 20 * time.Second
	noticesKept  = 7 * 24 * time.Hour

	backupsAfter   = 30 * time.Second
	leftoversAfter = 5 * time.Minute

	sampleAfter = 45 * time.Second
	alertsAfter = 90 * time.Second
	flowsAfter  = 2 * time.Minute
)

type job struct {
	name         string
	after, every time.Duration
	run          func(context.Context) error
	everywhere   bool // not only in the process that leads
}

// leader makes sure that only one process does this work.
type leader struct {
	db   *store.DB
	mu   sync.Mutex
	lock *store.Lock
}

func (l *leader) leads(ctx context.Context) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lock != nil && l.lock.Held(ctx) {
		return true
	}
	l.release()
	lock, err := l.db.TryLock(ctx, lockName)
	if err != nil && ctx.Err() == nil {
		slog.Error("could not ask for the reconciler's lock", "err", err)
	}
	l.lock = lock
	return lock != nil
}

func (l *leader) release() {
	if l.lock != nil {
		l.lock.Release()
		l.lock = nil
	}
}

// Start runs the background jobs until ctx ends, and returns a function that waits for them to finish.
func (r *Reconciler) Start(ctx context.Context) (wait func()) {
	w := &r.cfg.Work
	jobs := []job{{name: "reconcile", after: passEvery, every: passEvery, run: r.Pass}, {name: "database limits", every: w.DBQuotaEvery, run: r.CheckDatabases},
		{name: "bucket limits", every: w.StorageQuotaEvery, run: r.CheckBuckets}, {name: "images", after: imagesAfter, every: w.ImageWatchEvery, run: r.WatchImages},
		{name: "notifications", after: noticesAfter, every: noticesEvery, run: r.Deliver},
		{name: "old notifications", after: time.Hour, every: time.Hour, run: func(ctx context.Context) error { return store.PurgeNotices(ctx, r.db, noticesKept) }},
		{name: "health", every: healthKept, everywhere: true, run: func(ctx context.Context) error { r.refresh(ctx); return nil }},
		{name: "samples", after: sampleAfter, every: w.SampleEvery, run: r.Sample}, {name: "security alerts", after: alertsAfter, every: alerts.Every, run: r.Alerts}}
	if w.Backups {
		jobs = append(jobs, job{name: "backups", after: backupsAfter, every: w.Backup.Every, run: func(ctx context.Context) error { return r.Backups.Tick(ctx, time.Now()) }},
			job{name: "backup leftovers", after: leftoversAfter, every: w.Backup.SweepEvery, run: func(ctx context.Context) error {
				_, err := r.Backups.Sweep(ctx, time.Now())
				return err
			}})
	}
	if w.AuditRetention > 0 {
		jobs = append(jobs, job{name: "audit log", after: purgeAfter, every: purgeEvery, run: func(ctx context.Context) error {
			n, err := r.db.PurgeAudit(ctx, store.At(time.Now().Add(-w.AuditRetention)))
			slog.Info("purged the audit log", "rows", n)
			return err
		}})
	}
	l := &leader{db: r.db}
	if w.FlowRelay == "" {
		return start(ctx, l, jobs)
	}
	var feed sync.WaitGroup
	feed.Go(func() { r.flows.Run(ctx, l.leads) })
	stopped := start(ctx, l, append(jobs, job{name: "network flows", after: flowsAfter, every: alerts.Every, run: r.checkFlows}))
	return func() { feed.Wait(); stopped() }
}

func start(ctx context.Context, l *leader, jobs []job) (wait func()) {
	var all sync.WaitGroup
	for _, j := range jobs {
		all.Go(func() {
			next := time.NewTimer(j.after)
			defer next.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-next.C:
				}
				if j.everywhere || l.leads(ctx) {
					j.once(ctx)
				}
				next.Reset(j.every)
			}
		})
	}
	return func() {
		all.Wait()
		l.mu.Lock()
		defer l.mu.Unlock()
		l.release()
	}
}

func (j *job) once(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil { // a bug in one job must not take the API down
			slog.Error("a background job panicked", "job", j.name, "panic", p, "stack", string(debug.Stack()))
		}
	}()
	if err := j.run(ctx); err != nil && ctx.Err() == nil {
		slog.Error("a background job failed", "job", j.name, "err", err)
	}
}
