package alerts

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	flowWindow    = 10 * time.Minute
	mostApps      = 5000 // that are watched at once
	pruneEvery    = 5 * time.Second
	scanHosts     = 200 // different hosts in the window
	scanPorts     = 100 // different ports ...
	scanPortHosts = 10  // ... on at most this many hosts
	bruteHosts    = 50  // different hosts on one of the ports people sign in on
	dropped       = 100
	roomFactor    = 2 // a set of an app grows to this many times what raises an alert
	topPorts      = 3
)

var signInPorts = []int{22, 1433, 3306, 5432, 5900, 6379, 27017}

// Flow is a connection that an app's pod opened to the internet, or one that its network policy refused. Host only serves to
// count: it is never stored.
type Flow struct {
	App     int64
	Host    string
	Port    int
	Dropped bool
	At      time.Time
}

type portUse struct {
	n    int
	last time.Time
}

type refusal struct {
	at   time.Time
	port int
}

// appFlows are the last minutes of one app. The maps have when something was last seen.
type appFlows struct {
	hosts    map[string]time.Time
	ports    map[int]portUse
	signIn   map[int]map[string]time.Time
	refused  []refusal
	minutes  map[int64]int // new connections by minute
	prunedTo time.Time
}

// Flows adds up what apps connect to. What it keeps is limited, whatever an app does.
type Flows struct {
	mu       sync.Mutex
	apps     map[int64]*appFlows
	seen     int
	last     time.Time
	prunedTo time.Time
}

func NewFlows() *Flows { return &Flows{apps: map[int64]*appFlows{}} }

func older(cutoff time.Time) func(string, time.Time) bool {
	return func(_ string, t time.Time) bool { return t.Before(cutoff) }
}

func (a *appFlows) prune(cutoff time.Time) {
	a.prunedTo = cutoff
	maps.DeleteFunc(a.hosts, older(cutoff))
	maps.DeleteFunc(a.ports, func(_ int, p portUse) bool { return p.last.Before(cutoff) })
	for _, hosts := range a.signIn {
		maps.DeleteFunc(hosts, older(cutoff))
	}
	old := 0
	for old < len(a.refused) && a.refused[old].at.Before(cutoff) {
		old++
	}
	a.refused = slices.Delete(a.refused, 0, old)
	maps.DeleteFunc(a.minutes, func(m int64, _ int) bool { return m < cutoff.Unix()/60 })
}

// room reports whether a set may grow. A full one is cleaned first, but not for every flow: an app that floods a set must not
// have every flow pay for that.
func (a *appFlows) room(size func() int, trigger int, cutoff time.Time) bool {
	if size() >= trigger*roomFactor && cutoff.Sub(a.prunedTo) >= pruneEvery {
		a.prune(cutoff)
	}
	return size() < trigger*roomFactor
}

func (f *Flows) prune(cutoff time.Time) {
	maps.DeleteFunc(f.apps, func(_ int64, a *appFlows) bool {
		a.prune(cutoff)
		return len(a.refused)+len(a.minutes) == 0 // there are minutes for whatever else there is
	})
}

// Add counts a flow.
func (f *Flows) Add(x Flow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen++
	f.last = time.Now()
	cutoff := x.At.Add(-flowWindow)
	a := f.apps[x.App]
	if a == nil {
		if len(f.apps) >= mostApps && x.At.Sub(f.prunedTo) >= pruneEvery {
			f.prunedTo = x.At
			f.prune(cutoff)
		}
		if len(f.apps) >= mostApps {
			return
		}
		a = &appFlows{hosts: map[string]time.Time{}, ports: map[int]portUse{}, signIn: map[int]map[string]time.Time{}, minutes: map[int64]int{}}
		f.apps[x.App] = a
	}
	if x.Dropped {
		if a.room(func() int { return len(a.refused) }, dropped, cutoff) {
			a.refused = append(a.refused, refusal{x.At, x.Port})
		}
		return
	}
	note := func(hosts map[string]time.Time, trigger int) {
		if was, ok := hosts[x.Host]; ok && !x.At.After(was) {
			return
		} else if ok || a.room(func() int { return len(hosts) }, trigger, cutoff) {
			hosts[x.Host] = x.At
		}
	}
	note(a.hosts, scanHosts)
	if p, ok := a.ports[x.Port]; ok || a.room(func() int { return len(a.ports) }, scanPorts, cutoff) {
		if p.n++; x.At.After(p.last) {
			p.last = x.At
		}
		a.ports[x.Port] = p
	}
	if slices.Contains(signInPorts, x.Port) {
		if a.signIn[x.Port] == nil {
			a.signIn[x.Port] = map[string]time.Time{}
		}
		note(a.signIn[x.Port], bruteHosts)
	}
	a.minutes[x.At.Unix()/60]++
}

// span returns the first and the last of some times.
func span(all ...time.Time) (first, last time.Time) {
	return slices.MinFunc(all, time.Time.Compare), slices.MaxFunc(all, time.Time.Compare)
}

func most(ports map[int]int) []any {
	all := slices.SortedFunc(maps.Keys(ports), func(a, b int) int { return cmp.Or(cmp.Compare(ports[b], ports[a]), cmp.Compare(a, b)) })
	return list(all[:min(len(all), topPorts)])
}

func list(ports []int) []any {
	out := make([]any, len(ports))
	for i, p := range ports {
		out[i] = p
	}
	return out
}

// find returns the alerts for what is known at a time.
func (f *Flows) find(now time.Time) (out []store.Alert) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prune(now.Add(-flowWindow))
	for _, id := range slices.Sorted(maps.Keys(f.apps)) {
		out = append(out, f.apps[id].find(id)...)
	}
	return out
}

func (a *appFlows) find(id int64) (out []store.Alert) {
	window := minutes(flowWindow)
	add := func(kind, severity, message string, first, last time.Time, ev ...any) {
		out = append(out, about(kind, severity, id, message, first, last, append([]any{"app_id", id, "window_minutes", window}, ev...)...))
	}
	if hosts, ports := len(a.hosts), len(a.ports); hosts+ports > 0 {
		uses, seen, n := map[int]int{}, slices.Collect(maps.Values(a.hosts)), 0
		for port, p := range a.ports {
			uses[port] = p.n
			seen = append(seen, p.last)
		}
		for _, k := range a.minutes {
			n += k
		}
		first, last := span(seen...)
		base := []any{"new_connections", n, "distinct_destinations", hosts, "distinct_ports", ports, "top_ports", most(uses)}
		if hosts >= scanHosts {
			add("outbound_host_scan", "high", fmt.Sprintf("An app opened connections to %d distinct internet hosts in %d minutes (host scan pattern).", hosts, window), first, last, base...)
		}
		if ports >= scanPorts && hosts <= scanPortHosts {
			add("outbound_port_scan", "high", fmt.Sprintf("An app opened connections to %d distinct ports on %d internet hosts in %d minutes (port scan pattern).", ports, hosts, window), first, last, base...)
		}
		var on []int
		var names []string
		worst := 0
		seen = nil
		for _, port := range slices.Sorted(maps.Keys(a.signIn)) {
			if n := len(a.signIn[port]); n >= bruteHosts {
				on, names, worst = append(on, port), append(names, strconv.Itoa(port)), max(worst, n)
				seen = slices.AppendSeq(seen, maps.Values(a.signIn[port]))
			}
		}
		if len(on) > 0 {
			first, last := span(seen...)
			add("outbound_brute_force", "medium", fmt.Sprintf("An app opened connections to up to %d distinct internet hosts on login ports %s in %d minutes (brute-force fan-out).",
				worst, strings.Join(names, ", "), window), first, last, append(base, "brute_ports", list(on), "brute_max_destinations", worst)...)
		}
	}
	if n := len(a.refused); n >= dropped {
		uses := map[int]int{}
		for _, r := range a.refused {
			uses[r.port]++
		}
		add("outbound_blocked_ports", "low", fmt.Sprintf("An app repeatedly tried blocked outbound ports (%d dropped connections in %d minutes).", n, window),
			a.refused[0].at, a.refused[n-1].at, "dropped", n, "top_ports", most(uses))
	}
	return out
}

// CheckFlows raises alerts for what the apps connect to, except for apps that are deleted by now.
func (w *Watch) CheckFlows(ctx context.Context, f *Flows, now store.Time) (int, error) {
	found := f.find(now.Time)
	if len(found) == 0 {
		return 0, nil
	}
	var ids []any
	for _, a := range found {
		ids = append(ids, a.SubjectID)
	}
	in, args := store.In(ids)
	gone, err := store.AnyApps(ctx, w.DB, "deleted_at IS NOT NULL AND id IN "+in, args...)
	if err != nil {
		return 0, err
	}
	found = slices.DeleteFunc(found, func(a store.Alert) bool {
		return slices.ContainsFunc(gone, func(g *store.App) bool { return a.SubjectID == fmt.Sprint(g.ID) })
	})
	n, err := w.raise(ctx, found)
	f.mu.Lock()
	defer f.mu.Unlock()
	slog.Info("checked what the apps connect to", "flows", f.seen, "apps", len(f.apps), "alerts", n)
	return n, err
}

// Seen says how much was counted since the start.
type Seen struct {
	Flows, Apps int
	Last        store.Time // when the last flow came
}

func (f *Flows) Seen() (s Seen) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.Flows, s.Apps = f.seen, len(f.apps); !f.last.IsZero() {
		s.Last = store.At(f.last)
	}
	return s
}
