package reconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/seaburr/picopaas/server/internal/alerts"
	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// How the cluster and the database servers are doing, and what apps use. Port of app/health.py.

const healthKept = 15 * time.Second

// Snapshots shows the whole cluster; *kube.Client does.
type Snapshots interface {
	Snapshot(ctx context.Context) (*kube.Snapshot, error)
}

// Look is what was seen of the cluster at a time.
type Look struct {
	*kube.Snapshot
	At     time.Time
	Failed string // "" or why there is nothing in it
}

// ServerHealth is how a database server is doing: Health is nil when it doesn't answer, and Failed says why.
type ServerHealth struct {
	*dbadmin.Health
	Failed string
	at     time.Time
}

// health remembers answers for a moment, failures too, so that reloading a page doesn't burden what is slow already.
type health struct {
	mu      sync.Mutex
	look    *Look
	servers map[int64]*ServerHealth

	asking sync.Mutex // so that requests at the same moment ask the cluster once
}

func (r *Reconciler) newest(within time.Duration) *Look {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()
	if l := r.health.look; l != nil && time.Since(l.At) < within {
		return l
	}
	return nil
}

// Seen is the last look at the cluster however old, or nil. It never asks the cluster.
func (r *Reconciler) Seen() *Look { return r.newest(1 << 62) }

// refresh looks at the cluster.
func (r *Reconciler) refresh(ctx context.Context) *Look {
	l := &Look{At: time.Now()}
	var err error
	if l.Snapshot, err = r.Snapshots.Snapshot(ctx); err != nil {
		slog.Warn("could not look at the cluster", "err", err)
		l.Snapshot, l.Failed = &kube.Snapshot{Nodes: []kube.Node{}, Pods: []kube.PodUse{}, Errors: []string{}}, "cluster snapshot failed"
		if e, ok := errors.AsType[*kube.Error](err); ok {
			l.Failed += fmt.Sprintf(" (HTTP %d)", e.Status)
		}
	}
	r.health.mu.Lock()
	defer r.health.mu.Unlock()
	r.health.look = l
	return l
}

// Cluster returns the last look at the cluster. In a process with the background work, which looks all the time, nobody ever
// waits for one: there is nil until the first is there.
func (r *Reconciler) Cluster(ctx context.Context) *Look {
	if r.cfg.Work.Reconciler {
		return r.Seen()
	}
	r.health.asking.Lock()
	defer r.health.asking.Unlock()
	if l := r.newest(healthKept); l != nil {
		return l
	}
	return r.refresh(ctx)
}

// Server returns how a database server is doing.
func (r *Reconciler) Server(ctx context.Context, s *store.DBServer) *ServerHealth {
	r.health.mu.Lock()
	h := r.health.servers[s.ID]
	r.health.mu.Unlock()
	if h != nil && time.Since(h.at) < healthKept {
		return h
	}
	h = &ServerHealth{at: time.Now()}
	admin, err := r.server(s)
	if err == nil {
		h.Health, err = admin.Health(ctx)
	}
	if err != nil { // its text can have addresses and names
		slog.Warn("a database server doesn't say how it is", "server", s.ID, "why", dbadmin.Why(err))
		h.Health, h.Failed = nil, "unreachable or query failed"
		if e, ok := errors.AsType[*mysql.MySQLError](err); ok {
			h.Failed = fmt.Sprintf("server_health failed (mysql error %d)", e.Number)
		}
	}
	r.health.mu.Lock()
	defer r.health.mu.Unlock()
	r.health.servers[s.ID] = h
	return h
}

// ForgetServer has the next question go to the server again, because it changed or is gone.
func (r *Reconciler) ForgetServer(id int64) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()
	delete(r.health.servers, id)
}

// measured are the apps to note numbers of.
func (r *Reconciler) measured(ctx context.Context) ([]*store.App, error) {
	return store.Apps(ctx, r.db, "status NOT IN ('suspended', 'sleeping') ORDER BY id")
}

// Sample notes what every app uses, from the last look at the cluster.
func (r *Reconciler) Sample(ctx context.Context) error {
	l := r.Cluster(ctx)
	if l == nil || !l.Metrics {
		return nil
	}
	pods := map[string][]kube.PodUse{}
	for _, p := range l.Pods {
		pods[p.Namespace] = append(pods[p.Namespace], p)
	}
	apps, err := r.measured(ctx)
	now := store.Now()
	for _, a := range apps {
		s, each, known := store.AppSample{App: a.ID}, pyjson.Obj{}, false
		s.At, s.Pods = now, int64(max(1, len(pods[manifests.Name(a.ID)])))
		for _, p := range pods[manifests.Name(a.ID)] {
			if p.CPUUsedM == nil || p.MemUsedMi == nil {
				continue
			}
			known = true
			s.CPUM, s.MemMi = s.CPUM+*p.CPUUsedM, s.MemMi+*p.MemUsedMi
			each = append(each, pyjson.KV{K: p.Name, V: []any{*p.CPUUsedM, *p.MemUsedMi}})
		}
		if !known {
			continue
		}
		text, bad := pyjson.Marshal(each, pyjson.Default)
		if s.PerPod.String, s.PerPod.Valid = string(text), true; bad == nil {
			bad = r.db.AddSample(ctx, &s, r.cfg.MetricPoints)
		}
		err = errors.Join(err, bad)
	}
	return err
}

// sampleTraffic notes what every app received and sent since its pods started.
func (r *Reconciler) sampleTraffic(ctx context.Context) error {
	totals, err := r.Kube.NetworkTotals(ctx, r.kubelets)
	if err != nil {
		return err
	}
	apps, err := r.measured(ctx)
	if err != nil {
		return err
	}
	var all []store.Traffic
	now := store.Now()
	for _, a := range apps {
		if t, ok := totals[manifests.Name(a.ID)]; ok {
			all = append(all, store.Traffic{App: a.ID, At: now, RX: t.In, TX: t.Out})
		}
	}
	return r.db.AddTraffic(ctx, all, now.Ago(alerts.TrafficKept))
}

// Alerts checks the rules for security alerts, on fresh numbers.
func (r *Reconciler) Alerts(ctx context.Context) error {
	var bad error
	if r.cfg.Work.Traffic {
		if err := r.sampleTraffic(ctx); err != nil {
			bad = fmt.Errorf("measuring traffic: %w", err)
		}
	}
	_, err := r.watch.Run(ctx, store.Now())
	return errors.Join(bad, err)
}

func (r *Reconciler) checkFlows(ctx context.Context) error {
	_, err := r.watch.CheckFlows(ctx, r.flows.Counts, store.Now())
	return err
}

// FlowStatus says whether this process sees what apps connect to. Only the one that leads does.
type FlowStatus struct {
	alerts.Seen
	On, Running, Up bool
}

func (r *Reconciler) FlowStatus() FlowStatus {
	on := r.cfg.Work.FlowRelay != ""
	return FlowStatus{r.flows.Counts.Seen(), on, on && r.cfg.Work.Reconciler, r.flows.Up()}
}
