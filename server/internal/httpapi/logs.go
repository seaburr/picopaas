package httpapi

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/safely"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Reading an app's logs. Port of app/log_fetch.py and the logs route in app/routers/app_ops.py.

// Cluster is what the API asks the cluster itself; *kube.Client answers it.
type Cluster interface {
	PodInfos(ctx context.Context, namespace string) ([]kube.PodInfo, error)
	PodLogs(ctx context.Context, namespace string, tail int, pod string) (*kube.Logs, error)
	PodEvents(ctx context.Context, namespace, pod string) ([]kube.PodEvent, error)
	PlatformPods(ctx context.Context) ([]kube.PlatformPod, error)
	PlatformLog(ctx context.Context, namespace, pod, container string, o kube.LogOptions) ([]string, error)
}

const (
	logTail, logTailMax = 200, 1000
	podNameMax          = 253
	uptimeWait          = 2 * time.Second // for the time an app has been up, which its page can do without

	logReads     = 8 // at once; more than that get what an earlier read found
	logWait      = 2 * time.Second
	logReadMax   = 30 * time.Second
	logsKept     = 64
	logsKeptSize = 8 << 20
	logsKeptFor  = 5 * time.Minute
)

// logReader reads logs without keeping a request waiting: when the cluster takes too long, the answer is the last logs that
// were read. The read goes on and is there for the next request. Nothing is stored outside this process.
type logReader struct {
	wait  time.Duration
	slots chan struct{}

	mu   sync.Mutex
	kept map[logKey]*keptLogs
	size int
}

// logKey says what was read. The namespace comes from the app's id, after the check that the caller may see the app.
type logKey struct {
	namespace string
	tail      int
	pod       string
}

type keptLogs struct {
	*kube.Logs
	at, used time.Time
	size     int
}

func newLogReader() *logReader {
	return &logReader{wait: logWait, slots: make(chan struct{}, logReads), kept: map[logKey]*keptLogs{}}
}

// read returns the logs and when they were read; stale says that this was earlier. logs is nil when there are none in time.
// The only errors are kube.ErrUnknown and that the caller has gone.
func (l *logReader) read(ctx context.Context, c Cluster, k logKey) (logs *kube.Logs, at time.Time, stale bool, err error) {
	type result struct {
		logs *kube.Logs
		err  error
	}
	select {
	case l.slots <- struct{}{}:
		done := make(chan result, 1)
		go func() {
			defer func() { <-l.slots }()
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logReadMax)
			defer cancel()
			var logs *kube.Logs
			err := safely.Do(func() (err error) { // what apps write is in there
				logs, err = c.PodLogs(ctx, k.namespace, k.tail, k.pod)
				return err
			})
			if err == nil {
				l.keep(k, logs)
			}
			done <- result{logs, err}
		}()
		timer := time.NewTimer(l.wait)
		defer timer.Stop()
		select {
		case r := <-done:
			if r.err == nil || errors.Is(r.err, kube.ErrUnknown) {
				return r.logs, time.Now(), false, r.err
			}
			slog.Warn("reading logs failed", "namespace", k.namespace, "err", r.err)
		case <-timer.C:
			slog.Warn("reading logs takes too long", "namespace", k.namespace)
		case <-ctx.Done():
			return nil, time.Time{}, false, ctx.Err()
		}
	default:
		slog.Warn("too many logs are being read", "namespace", k.namespace)
	}
	logs, at = l.last(k)
	return logs, at, logs != nil, nil
}

func (l *logReader) keep(k logKey, logs *kube.Logs) {
	size := 256
	for _, line := range logs.Lines {
		size += len(line)
	}
	for _, s := range logs.Sections {
		for _, line := range s.Lines {
			size += len(line)
		}
	}
	if size > logsKeptSize {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.drop(k)
	now := time.Now()
	l.kept[k], l.size = &keptLogs{logs, now, now, size}, l.size+size
	for len(l.kept) > logsKept || l.size > logsKeptSize {
		var oldest logKey
		used := now.Add(time.Hour)
		for k, e := range l.kept {
			if e.used.Before(used) {
				oldest, used = k, e.used
			}
		}
		l.drop(oldest)
	}
}

func (l *logReader) drop(k logKey) {
	if e := l.kept[k]; e != nil {
		l.size -= e.size
		delete(l.kept, k)
	}
}

func (l *logReader) last(k logKey) (*kube.Logs, time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.kept[k]
	if e == nil {
		return nil, time.Time{}
	}
	if time.Since(e.at) > logsKeptFor {
		l.drop(k)
		return nil, time.Time{}
	}
	e.used = time.Now()
	return e.Logs, e.at
}

// zulu is a time from outside the database, which Python sends with its zone.
func zulu(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return store.At(t).JSON().(string) + "Z"
}

// orNull sends an empty text as null.
func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// started is when a pod's container started, or else the pod.
func started(p *kube.PodInfo) time.Time {
	if p.Started.IsZero() {
		return p.Created
	}
	return p.Started
}

func uptime(p *kube.PodInfo) (seconds int64, ok bool) {
	at := started(p)
	return max(0, int64(time.Since(at).Seconds())), p.Phase == "Running" && !at.IsZero()
}

func (s *Server) appLogs(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m := pyval.Query(r.URL.RawQuery)
	tail, sent := m.Int("tail", false, false, 1, math.MaxInt64)
	if !sent {
		tail = logTail
	}
	pod, named := m.Str("pod", pyval.Str{Max: podNameMax})
	if err := pyval.Join(e1, m.Done()); err != nil {
		return nil, err
	}
	a, err := s.managed(r, id)
	if err != nil {
		return nil, err
	}
	logs, at, stale, err := s.logs.read(r.Context(), s.cluster, logKey{manifests.Name(a.ID), int(min(tail, logTailMax)), pod})
	if errors.Is(err, kube.ErrUnknown) || err == nil && logs != nil && named && pod == "" && len(logs.Pods) > 0 { // no pod has an empty name
		return nil, fail(404, noPod)
	}
	if err != nil {
		return nil, err
	}
	partial := logs == nil
	if partial {
		logs = &kube.Logs{Note: "Couldn't read the logs right now. Try again in a moment."}
	}
	note := logs.Note
	if stale {
		note = cmp.Or(note, "Kubernetes is slow to answer; showing the last logs read.")
	}
	names, pods, sections := []string{}, []pyjson.Obj{}, []pyjson.Obj{}
	var longest any
	for i := range logs.Pods {
		p := &logs.Pods[i]
		var up any
		if n, ok := uptime(p); ok {
			up = n
			if was, _ := longest.(int64); p.Current && (longest == nil || n > was) {
				longest = n
			}
		}
		names = append(names, p.Name)
		pods = append(pods, pyjson.Obj{{K: "name", V: p.Name}, {K: "created_at", V: zulu(p.Created)}, {K: "phase", V: orNull(p.Phase)}, {K: "ready", V: p.Ready},
			{K: "current", V: p.Current}, {K: "started_at", V: zulu(p.Started)}, {K: "uptime_seconds", V: up}})
	}
	for _, x := range logs.Sections {
		sections = append(sections, pyjson.Obj{{K: "pod", V: x.Pod}, {K: "lines", V: some(x.Lines)}, {K: "note", V: orNull(x.Note)}, {K: "restarts", V: x.Restarts}})
	}
	return &response{status: 200, value: pyjson.Obj{{K: "lines", V: some(logs.Lines)}, {K: "pod", V: orNull(logs.Pod)}, {K: "note", V: orNull(note)}, {K: "pods", V: names},
		{K: "sections", V: sections}, {K: "pod_info", V: pods}, {K: "uptime_seconds", V: longest}, {K: "stale", V: stale}, {K: "partial", V: partial}, {K: "as_of", V: zulu(at)}}}, nil
}

// some makes no lines an empty list.
func some(lines []string) []string {
	if lines == nil {
		return []string{}
	}
	return lines
}

// runningSince is when the pods that serve an app now started, or null when that isn't known.
func (s *Server) runningSince(ctx context.Context, a *store.App) any {
	if a.Status == "suspended" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, uptimeWait)
	defer cancel()
	pods, err := s.cluster.PodInfos(ctx, manifests.Name(a.ID))
	if err != nil {
		slog.Debug("no uptime for an app", "app", a.ID, "err", err)
	}
	var first time.Time
	for i := range pods {
		if at := started(&pods[i]); pods[i].Current && pods[i].Phase == "Running" && !at.IsZero() && (first.IsZero() || at.Before(first)) {
			first = at
		}
	}
	return zulu(first.Truncate(time.Second))
}
