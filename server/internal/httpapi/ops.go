package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/store"
)

// How an app is doing, and the buttons for it. Port of app/routers/app_ops.py. An administrator may use these on any app.

const (
	notThere = "App not found."
	noPod    = "Pod not found."

	eventsNote = "# Kubernetes keeps events for only about 1 hour, so older events are gone."
)

// managed finds a live app that the caller manages: as a member of its project or as an administrator.
func (s *Server) managed(r *request, id int64) (*store.App, error) {
	return s.managedApp(r, id, notThere)
}

// managedApp is managed with the text for an app that isn't there.
func (s *Server) managedApp(r *request, id int64, missing string) (*store.App, error) {
	if !r.user.Admin() {
		return s.memberApp(r, id, missing)
	}
	a, err := store.FindApp(r.Context(), s.db, "id = ?", id)
	if err == nil && a == nil {
		return nil, fail(404, missing)
	}
	return a, err
}

// onManaged is onApp for managed.
func onManaged(fn func(*Server, *request, *store.App) (*response, error)) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		id, err := r.id("app_id")
		if err != nil {
			return nil, err
		}
		a, err := s.managed(r, id)
		if err != nil {
			return nil, err
		}
		return fn(s, r, a)
	}
}

// --- what happened ---

var eventFormat = regexp.MustCompile("^(text|json)$")

// oneLine keeps an app from writing lines of its own into the download.
func oneLine(s string) string { return strings.Join(strings.FieldsFunc(s, pyval.Space), " ") }

// fileName makes a name safe for a header: ASCII letters, digits, "-", "_" and ".".
func fileName(s string) string {
	return strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.", c) {
			return c
		}
		return '-'
	}, s)
}

func (s *Server) podEvents(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m := pyval.Query(r.URL.RawQuery)
	format, _ := m.Str("format", pyval.Str{Pattern: eventFormat})
	if err := pyval.Join(e1, m.Done()); err != nil {
		return nil, err
	}
	a, err := s.managed(r, id)
	if err != nil {
		return nil, err
	}
	pod := r.params["pod"]
	events, err := s.cluster.PodEvents(r.Context(), manifests.Name(a.ID), pod)
	if errors.Is(err, kube.ErrUnknown) {
		return nil, fail(404, noPod)
	}
	if err != nil {
		slog.Warn("reading a pod's events failed", "app", a.ID, "err", err)
		return nil, fail(502, "Couldn't read the pod events right now. Try again in a moment.")
	}
	at := func(e *kube.PodEvent) (string, bool) { t, ok := zulu(e.At).(string); return t, ok }
	if format == "json" {
		out := []pyjson.Obj{}
		for i := range events {
			e := &events[i]
			var when, count any
			if e.Count > 0 {
				count = e.Count
			}
			if t, ok := at(e); ok {
				when = strings.TrimSuffix(t, "Z") + "+00:00"
			}
			out = append(out, pyjson.Obj{{K: "at", V: when}, {K: "type", V: orNull(e.Type)}, {K: "reason", V: orNull(e.Reason)}, {K: "count", V: count}, {K: "message", V: orNull(e.Message)}})
		}
		return &response{status: 200, value: out}, nil
	}
	var b strings.Builder
	fmt.Fprintln(&b, eventsNote)
	for i := range events {
		e := &events[i]
		when, ok := at(e)
		if !ok {
			when = "-"
		}
		fmt.Fprintf(&b, "%s  %s  %s  x%d  %s\n", when, oneLine(e.Type), oneLine(e.Reason), max(e.Count, 1), oneLine(e.Message))
	}
	if len(events) == 0 {
		fmt.Fprintln(&b, "(no events)")
	}
	r.header.Set("Content-Type", "text/plain; charset=utf-8")
	r.header.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s-events.txt"`, fileName(a.Name), fileName(pod)))
	return &response{status: 200, stream: func(w io.Writer) error { _, err := io.WriteString(w, b.String()); return err }}, nil
}

func eventOut(e *store.Event) pyjson.Obj {
	return pyjson.Obj{{K: "id", V: e.ID}, {K: "dismissed_at", V: e.Dismissed.JSON()}, {K: "at", V: e.At.JSON()}, {K: "kind", V: e.Kind}, {K: "message", V: e.Message}}
}

func (s *Server) appEvents(r *request, a *store.App) (*response, error) {
	events, err := store.Events(r.Context(), s.db, a.ID)
	out := make([]pyjson.Obj, len(events))
	for i, e := range events {
		out[i] = eventOut(e)
	}
	return &response{status: 200, value: out}, err
}

// dismissEvent hides an event as an alert, or shows it again.
func dismissEvent(hide bool) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		id, e1 := r.id("app_id")
		event, e2 := r.id("event_id")
		if err := pyval.Join(e1, e2); err != nil {
			return nil, err
		}
		a, err := s.managed(r, id)
		if err != nil {
			return nil, err
		}
		ctx := r.Context()
		find := func() (*store.Event, error) {
			events, err := store.Events(ctx, s.db, a.ID)
			if err != nil {
				return nil, err
			}
			i := slices.IndexFunc(events, func(e *store.Event) bool { return e.ID == event })
			if i < 0 {
				return nil, fail(404, "Alert not found.")
			}
			return events[i], nil
		}
		e, err := find()
		if err != nil {
			return nil, err
		}
		if e.Dismissed.Valid != hide {
			at := store.Time{}
			if hide {
				at = store.Now()
			}
			if err := store.DismissEvent(ctx, s.db, e.ID, at); err != nil {
				return nil, err
			}
			if e, err = find(); err != nil { // MySQL keeps whole seconds, so answer with what is stored
				return nil, err
			}
		}
		return &response{status: 200, value: eventOut(e)}, nil
	}
}

// dismissAlert hides what the app's page warns about now. The next event or another problem with the image shows again.
func (s *Server) dismissAlert(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m := pyval.Path(r.params)
	kind, _ := m.OneOf("kind", true, false, "event", "image_update")
	if err := pyval.Join(e1, m.Done()); err != nil {
		return nil, err
	}
	a, err := s.memberApp(r, id, notThere)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if kind == "image_update" {
		if a.UpdateError.String != "" {
			err = store.DismissUpdateError(ctx, s.db, a)
		}
	} else {
		var views []*store.AppView
		if views, err = store.Views(ctx, s.db, []*store.App{a}); err == nil && views[0].Alert != nil && !views[0].Alert.Dismissed.Valid {
			err = store.DismissEvent(ctx, s.db, views[0].Alert.ID, store.Now())
		}
	}
	if err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.alert_dismiss", "app", id, kind)
	return s.changedApp(ctx, id)
}

// --- how much it uses ---

// perPod reads what each pod used. A sample that can't be read, or is from before this was kept, has nothing.
func perPod(raw sql.NullString) pyjson.Obj {
	v, err := pyjson.Unmarshal([]byte(raw.String))
	pods, ok := v.(pyjson.Obj)
	if err != nil || !ok {
		return pyjson.Obj{}
	}
	out := make(pyjson.Obj, 0, len(pods))
	for _, p := range pods {
		use, ok := p.V.([]any)
		if !ok || len(use) < 2 {
			return pyjson.Obj{}
		}
		cpu, ok1 := whole(use[0])
		mem, ok2 := whole(use[1])
		if !ok1 || !ok2 {
			return pyjson.Obj{}
		}
		out = append(out, pyjson.KV{K: p.K, V: pyjson.Obj{{K: "cpu_m", V: cpu}, {K: "mem_mi", V: mem}}})
	}
	return out
}

func whole(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case float64:
		return int64(n), n == n && math.Abs(n) < 1<<53
	}
	return 0, false
}

func (s *Server) metricsHistory(r *request, a *store.App) (*response, error) {
	ctx := r.Context()
	samples, err := store.Samples(ctx, s.db, a.ID, s.cfg.MetricPoints)
	if err != nil {
		return nil, err
	}
	limits, replicas := s.rules.Effective(ctx, a), max(1, a.Replicas)
	pods := replicas
	if len(samples) > 0 {
		pods = max(1, samples[0].Pods)
	}
	points := make([]pyjson.Obj, 0, len(samples))
	for _, x := range slices.Backward(samples) {
		points = append(points, pyjson.Obj{{K: "ts", V: x.At.JSON()}, {K: "cpu_m", V: x.CPUM}, {K: "mem_mi", V: x.MemMi}, {K: "pods", V: max(1, x.Pods)}, {K: "per_pod", V: perPod(x.PerPod)}})
	}
	slots := max(replicas, pods) // what the newest sample can be compared with, also while the app is being scaled
	return &response{status: 200, value: pyjson.Obj{{K: "points", V: points}, {K: "cpu_limit_m", V: limits.CPULimitM}, {K: "mem_limit_mi", V: limits.MemLimitMi},
		{K: "replicas", V: replicas}, {K: "pods", V: pods}, {K: "cpu_capacity_m", V: slots * limits.CPULimitM}, {K: "mem_capacity_mi", V: slots * limits.MemLimitMi}}}, nil
}

// --- its image ---

func suspendedSo(what string) error { return fail(409, "This app is suspended, so "+what) }

// restartApp gives an app new pods, with what its image's tag names by now. If that image may not run here or the registry
// doesn't answer, the app starts again with the image it has.
func (s *Server) restartApp(r *request, a *store.App) (*response, error) {
	const stopped = "it can't be restarted."
	if a.Status == "suspended" {
		return nil, suspendedSo(stopped)
	}
	ctx := r.Context()
	if _, err := s.work.Refresh(ctx, a, r.user); err != nil {
		slog.Error("looking for a newer image before a restart failed", "app", a.ID, "err", err)
	}
	ok, err := store.RestartApp(ctx, s.db, a.ID, reconciler.Nonce())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, suspendedSo(stopped)
	}
	s.db.Audit(ctx, r.user, "", "app.restart", "app", a.ID, "")
	return s.changedApp(ctx, a.ID)
}

func (s *Server) checkForImage(r *request, a *store.App) (*response, error) {
	if a.Status == "suspended" {
		return nil, suspendedSo("its image can't be updated.")
	}
	ctx := r.Context()
	outcome, err := s.work.Refresh(ctx, a, r.user)
	if err != nil {
		return nil, err
	}
	if outcome == reconciler.Unknown {
		return nil, fail(502, "Couldn't reach the registry to check the image. Try again in a moment.")
	}
	return s.changedApp(ctx, a.ID)
}

func (s *Server) imageHistory(r *request, a *store.App) (*response, error) {
	versions, err := store.Versions(r.Context(), s.db, a.ID)
	out := make([]pyjson.Obj, len(versions))
	for i, v := range versions {
		out[i] = pyjson.Obj{{K: "digest", V: v.Digest}, {K: "image_ref", V: v.Image}, {K: "created_at", V: v.CreatedAt.JSON()}, {K: "current", V: v.Digest == a.Digest.String}}
	}
	return &response{status: 200, value: out}, err
}

func (s *Server) rollback(r *request) (*response, error) {
	const stopped = "it can't be rolled back."
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var digest string
	if e2 == nil {
		digest, _ = m.Str("digest", pyval.Str{Required: true, Min: 1, Max: 80})
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.managed(r, id)
	if err != nil {
		return nil, err
	}
	if a.Status == "suspended" {
		return nil, suspendedSo(stopped)
	}
	ctx := r.Context()
	var line string
	err = s.changing(ctx, id, func(tx *store.Tx, a *store.App) error {
		if a.Status == "suspended" {
			return suspendedSo(stopped)
		}
		versions, err := store.Versions(ctx, tx, id)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(versions, func(v *store.Version) bool { return v.Digest == digest })
		if i < 0 {
			return fail(400, "That version isn't in this app's recent history.")
		}
		line = store.Cut(a.Digest.String, 19) + " -> " + store.Cut(digest, 19)
		return store.UseVersion(ctx, tx, a, versions[i])
	})
	if err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.rollback", "app", id, line)
	return s.changedApp(ctx, id)
}

// changing runs fn on an app while nobody else can change it.
func (s *Server) changing(ctx context.Context, id int64, fn func(*store.Tx, *store.App) error) error {
	return s.db.Locked(ctx, store.Locks{App: id}, func(tx *store.Tx) error {
		a, err := store.FindApp(ctx, tx, "id = ?", id)
		if err != nil {
			return err
		}
		if a == nil {
			return fail(404, notThere)
		}
		return fn(tx, a)
	})
}
