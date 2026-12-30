package reconciler

import (
	"context"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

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
)

type job struct {
	name         string
	after, every time.Duration
	run          func(context.Context) error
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
	jobs := []job{{"reconcile", passEvery, passEvery, r.Pass}, {"database limits", 0, w.DBQuotaEvery, r.CheckDatabases},
		{"bucket limits", 0, w.StorageQuotaEvery, r.CheckBuckets}, {"images", imagesAfter, w.ImageWatchEvery, r.WatchImages},
		{"notifications", noticesAfter, noticesEvery, r.Deliver}, {"old notifications", time.Hour, time.Hour, func(ctx context.Context) error {
			return store.PurgeNotices(ctx, r.db, noticesKept)
		}}}
	if w.AuditRetention > 0 {
		jobs = append(jobs, job{"audit log", purgeAfter, purgeEvery, func(ctx context.Context) error {
			n, err := r.db.PurgeAudit(ctx, store.At(time.Now().Add(-w.AuditRetention)))
			slog.Info("purged the audit log", "rows", n)
			return err
		}})
	}
	return start(ctx, &leader{db: r.db}, jobs)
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
				if l.leads(ctx) {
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
