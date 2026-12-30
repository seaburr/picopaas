package kube

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	container    = "app"
	lineMax      = 2000 // characters of a log line
	previousTail = 50   // lines of the container before a restart
	podsMax      = 10   // pods whose logs one request reads
	listTTL      = 10 * time.Second
	listsMax     = 256
)

var (
	// ErrUnknown: there is no such pod or job.
	ErrUnknown = errors.New("kube: unknown pod or job")
	errOutside = errors.New("kube: not a namespace this may read")
)

type terminated struct {
	ExitCode   *int64
	Reason     string
	FinishedAt stamp
}

type pod struct {
	Metadata meta
	Spec     struct {
		NodeName   string
		Containers []struct {
			Name      string
			Resources struct{ Requests, Limits map[string]quantity }
		}
	}
	Status struct {
		Phase, Reason, Message string
		StartTime              stamp
		Conditions             []condition
		ContainerStatuses      []containerStatus
	}
}

type containerStatus struct {
	Name         string
	Ready        bool
	RestartCount int64
	State        struct {
		Waiting    struct{ Reason, Message string }
		Running    struct{ StartedAt stamp }
		Terminated *terminated
	}
	LastState struct{ Terminated *terminated }
}

type condition struct {
	Type, Status, Reason, Message string
	LastTransitionTime            stamp
}

func (p *pod) finished() bool { return p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" }

// ofApp is false for the platform's backup pods and for job pods, which also run in an app's namespace. They say nothing
// about the app, and its owner can't address them.
func (p *pod) ofApp() bool {
	_, backup := p.Metadata.Labels["picopaas.io/backup"]
	_, job := p.Metadata.Labels[jobLabel]
	return !backup && !job
}

func (p *pod) rollout() string { return p.Metadata.Labels["pod-template-hash"] }

func isApp(namespace string) bool { return strings.HasPrefix(namespace, "app-") }

func (c *Client) pods(ctx context.Context, namespace, selector string) ([]pod, error) {
	var q url.Values
	if selector != "" {
		q = url.Values{"labelSelector": {selector}}
	}
	var l list[pod]
	err := c.get(ctx, address("Pod", namespace, ""), q, &l)
	return l.Items, err
}

func only(pods []pod, keep func(*pod) bool) (out []pod) {
	for i := range pods {
		if keep(&pods[i]) {
			out = append(out, pods[i])
		}
	}
	return out
}

func (c *Client) ofApp(ctx context.Context, namespace string) ([]pod, error) {
	pods, err := c.pods(ctx, namespace, "")
	return only(pods, (*pod).ofApp), err
}

// newest returns the pod that was created last, the first one of a tie. pods isn't empty.
func newest(pods []pod) *pod {
	p := slices.MaxFunc(pods, func(a, b pod) int { return cmp.Compare(a.Metadata.CreationTimestamp, b.Metadata.CreationTimestamp) })
	return &p
}

// current returns the pods that say how the app is now: those of its newest rollout. A crashed pod of an older one must not
// keep the app in an error, and a failing new one still shows.
func current(pods []pod) []pod {
	live := only(pods, func(p *pod) bool { return p.Metadata.DeletionTimestamp == "" })
	if len(live) == 0 {
		return pods
	}
	h := newest(live).rollout()
	if h == "" {
		return live
	}
	return only(live, func(p *pod) bool { return p.rollout() == h })
}

// failure is what keeps a pod from running until something is changed, or "".
func (p *pod) failure() string {
	if p.Status.Reason == "Evicted" && strings.Contains(strings.ToLower(p.Status.Message), "ephemeral") {
		return "disk"
	}
	for _, s := range p.Status.ContainerStatuses {
		wait, now, last := s.State.Waiting, s.State.Terminated, s.LastState.Terminated
		if now != nil && now.Reason == "OOMKilled" || wait.Reason == "CrashLoopBackOff" && last != nil && last.Reason == "OOMKilled" {
			return "oom"
		}
		switch wait.Reason {
		case "ImagePullBackOff", "ErrImagePull":
			return "image_pull"
		case "CrashLoopBackOff":
			return "crash_loop"
		case "CreateContainerConfigError":
			if strings.Contains(wait.Message, "runAsNonRoot") {
				return "root_image"
			}
			return "config"
		}
	}
	return ""
}

// Status is "running", "deploying", or "error: " and a code that the reconciler has a text for.
func (c *Client) Status(ctx context.Context, namespace string) (string, error) {
	pods, err := c.ofApp(ctx, namespace)
	if err != nil {
		return "", err
	}
	serving := slices.ContainsFunc(pods, func(p pod) bool {
		return p.Status.Phase == "Running" && slices.ContainsFunc(p.Status.ContainerStatuses, func(s containerStatus) bool { return s.Ready })
	})
	for _, p := range current(pods) {
		if code := p.failure(); code != "" && (code != "disk" || !serving) { // an evicted pod stays listed after its replacement serves
			return "error: " + code, nil
		}
	}
	var l list[struct {
		Metadata meta
		Spec     struct{ Replicas *int64 }
		Status   struct {
			ObservedGeneration, Replicas, UpdatedReplicas, ReadyReplicas int64
			Conditions                                                   []condition
		}
	}]
	if err := c.get(ctx, address("Deployment", namespace, ""), nil, &l); err != nil {
		return "", err
	}
	if len(l.Items) == 0 {
		return "deploying", nil
	}
	d := l.Items[0]
	for _, k := range d.Status.Conditions { // while an old pod is still ready, this would look like a slow rollout
		if k.Type == "ReplicaFailure" && k.Status == "True" {
			if strings.Contains(k.Message, "exceeded quota") {
				return "error: quota", nil
			}
			return "error: replica_failure", nil
		}
	}
	want, s := int64(1), d.Status
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	// until every pod is a new one, an old one may be what answers
	if s.ObservedGeneration < d.Metadata.Generation || s.UpdatedReplicas < want || s.Replicas > s.UpdatedReplicas || s.ReadyReplicas < 1 {
		return "deploying", nil
	}
	return "running", nil
}

// Used is what the pods in a namespace may use together, the ones being replaced included. The quota counts the same.
type Used struct{ CPUM, MemMi, EphemeralMi, Pods int64 }

func (c *Client) UsedLimits(ctx context.Context, namespace string) (u Used, err error) {
	pods, err := c.pods(ctx, namespace, "")
	for _, p := range pods {
		if p.finished() {
			continue
		}
		u.Pods++
		for _, k := range p.Spec.Containers {
			u.CPUM += k.Resources.Limits["cpu"].milli()
			u.MemMi += k.Resources.Limits["memory"].mi()
			u.EphemeralMi += k.Resources.Limits["ephemeral-storage"].mi()
		}
	}
	return u, err
}

// PendingHint says what an app that isn't ready looks like: "not_ready" (it runs but doesn't answer), "waiting" or "none".
func (c *Client) PendingHint(ctx context.Context, namespace string) (string, error) {
	pods, err := c.ofApp(ctx, namespace)
	switch {
	case slices.ContainsFunc(pods, func(p pod) bool { return p.Status.Phase == "Running" }):
		return "not_ready", err
	case len(pods) > 0:
		return "waiting", err
	}
	return "none", err
}

// Event is a restart of an app. Its key is the same whenever it is seen again.
type Event struct {
	Key, Kind string // disk, evicted, oom, crashed
	At        time.Time
	ExitCode  int64
}

func (p *pod) restarts() (out []Event) {
	now := time.Now().UTC()
	at := func(t time.Time) time.Time {
		if t.IsZero() {
			return now
		}
		return t
	}
	id := cmp.Or(p.Metadata.UID, p.Metadata.Name, "?")
	if p.Status.Reason == "Evicted" {
		kind, when := "evicted", stamp("")
		if strings.Contains(strings.ToLower(p.Status.Message), "ephemeral") {
			kind = "disk"
		}
		for _, k := range p.Status.Conditions {
			if k.Type == "DisruptionTarget" {
				when = k.LastTransitionTime
			}
		}
		return []Event{{Key: id + ":evicted", Kind: kind, At: at(firstTime(when, p.Status.StartTime, p.Metadata.CreationTimestamp))}}
	}
	for _, s := range p.Status.ContainerStatuses {
		t := s.LastState.Terminated
		if t == nil {
			continue
		}
		e := Event{Key: fmt.Sprintf("%s:%d:%s", id, s.RestartCount, t.FinishedAt), At: at(t.FinishedAt.time())}
		if t.ExitCode != nil {
			e.ExitCode = *t.ExitCode
		}
		if t.Reason == "OOMKilled" {
			e.Kind = "oom"
		} else if e.ExitCode != 0 {
			e.Kind = "crashed"
		} else {
			continue
		}
		e.Key += ":" + e.Kind
		out = append(out, e)
	}
	return out
}

// Restarts are the restarts of every app, by namespace.
func (c *Client) Restarts(ctx context.Context) (map[string][]Event, error) {
	pods, err := c.pods(ctx, "", "")
	out := map[string][]Event{}
	for i := range pods {
		if p := &pods[i]; isApp(p.Metadata.Namespace) && p.ofApp() {
			if e := p.restarts(); e != nil {
				out[p.Metadata.Namespace] = append(out[p.Metadata.Namespace], e...)
			}
		}
	}
	return out, err
}

// DeleteFinishedPods removes the pods of apps that ended longer ago than age. Kubernetes keeps thousands of them.
func (c *Client) DeleteFinishedPods(ctx context.Context, age time.Duration) (n int, err error) {
	pods, err := c.pods(ctx, "", "")
	for i := range pods {
		p := &pods[i]
		if !isApp(p.Metadata.Namespace) || !p.finished() || p.Metadata.Name == "" {
			continue
		}
		var ended time.Time
		for _, s := range p.Status.ContainerStatuses {
			if t := s.State.Terminated; t != nil && t.FinishedAt.time().After(ended) {
				ended = t.FinishedAt.time()
			}
		}
		if ended.IsZero() {
			ended = firstTime(p.Status.StartTime, p.Metadata.CreationTimestamp)
		}
		if ended.IsZero() || time.Since(ended) < age {
			continue
		}
		if err := c.Delete(ctx, "Pod", p.Metadata.Namespace, p.Metadata.Name); err != nil { // the next round tries again
			slog.WarnContext(ctx, "deleting a finished pod failed", "namespace", p.Metadata.Namespace, "pod", p.Metadata.Name, "error", err)
			continue
		}
		n++
	}
	return n, err
}

// --- what owners see ---

// PodInfo describes a pod in the pod picker.
type PodInfo struct {
	Name, Phase, Rollout        string
	Created, Started            time.Time // Started: its container, or else the pod
	Ready, Current, Terminating bool
	restarts                    int64
}

func (p *pod) info() PodInfo {
	i := PodInfo{Name: p.Metadata.Name, Phase: p.Status.Phase, Rollout: p.rollout(), Created: p.Metadata.CreationTimestamp.time(), Terminating: p.Metadata.DeletionTimestamp != ""}
	for _, k := range p.Status.Conditions {
		if k.Type == "Ready" {
			i.Ready = k.Status == "True"
		}
	}
	var started, pod stamp
	if s := p.Status.ContainerStatuses; len(s) > 0 {
		started, i.restarts = s[0].State.Running.StartedAt, s[0].RestartCount
	}
	if i.Phase == "Running" {
		pod = p.Status.StartTime
	}
	i.Started = firstTime(started, pod, p.Metadata.CreationTimestamp)
	return i
}

// selectPods returns the pods to show, the current ones first. Finished pods only show when nothing else is there.
func selectPods(pods []pod) []PodInfo {
	if live := only(pods, func(p *pod) bool { return p.Metadata.DeletionTimestamp == "" }); len(live) > 0 {
		pods = live
	}
	all := make([]PodInfo, len(pods))
	for i := range pods {
		all[i] = pods[i].info()
	}
	markCurrent(all)
	latest := func(a, b PodInfo) int { return cmp.Or(b.Created.Compare(a.Created), cmp.Compare(a.Name, b.Name)) }
	live := slices.DeleteFunc(slices.Clone(all), func(i PodInfo) bool { return i.Phase == "Succeeded" || i.Phase == "Failed" })
	if len(live) == 0 {
		slices.SortStableFunc(all, latest)
		return all[:min(1, len(all))]
	}
	last := func(b bool) int {
		if b {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(live, func(a, b PodInfo) int {
		return cmp.Or(last(a.Current)-last(b.Current), last(a.Phase == "Running")-last(b.Phase == "Running"), latest(a, b))
	})
	return live[:min(podsMax, len(live))]
}

// markCurrent marks the ready pods of the newest rollout.
func markCurrent(all []PodInfo) {
	var top *PodInfo
	for i := range all {
		if p := &all[i]; !p.Terminating && (top == nil || p.Created.After(top.Created)) {
			top = p
		}
	}
	if top == nil {
		return
	}
	good := func(p *PodInfo) bool { return !p.Terminating && p.Phase == "Running" && p.Ready }
	if h := top.Rollout; h != "" {
		for i := range all {
			all[i].Current = good(&all[i]) && all[i].Rollout == h
		}
		return
	}
	var latest time.Time
	for i := range all {
		if p := &all[i]; good(p) && p.Created.After(latest) {
			latest = p.Created
		}
	}
	for i := range all {
		all[i].Current = good(&all[i]) && all[i].Created.Equal(latest)
	}
}

// appPods lists the pods of an app, or returns the list of up to ten seconds ago.
func (c *Client) appPods(ctx context.Context, namespace string) ([]pod, error) {
	c.mu.Lock()
	hit, ok := c.listed[namespace]
	c.mu.Unlock()
	if ok && time.Since(hit.at) < listTTL {
		return hit.pods, nil
	}
	pods, err := c.ofApp(ctx, namespace)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.listed) >= listsMax {
		for ns, l := range c.listed {
			if time.Since(l.at) >= listTTL {
				delete(c.listed, ns)
			}
		}
		if len(c.listed) >= listsMax {
			clear(c.listed)
		}
	}
	c.listed[namespace] = listing{time.Now(), pods}
	return pods, nil
}

// PodInfos are the pods of an app that its owner sees.
func (c *Client) PodInfos(ctx context.Context, namespace string) ([]PodInfo, error) {
	if !isApp(namespace) {
		return nil, errOutside
	}
	pods, err := c.appPods(ctx, namespace)
	return selectPods(pods), err
}

// Logs are the last lines of an app's pods.
type Logs struct {
	Pod      string // when there is only one
	Lines    []string
	Note     string
	Pods     []PodInfo
	Sections []Section
}

// Section is the log of one pod.
type Section struct {
	Pod, Note string
	Lines     []string
	Restarts  int64
}

// PodLogs reads the last lines of every pod of an app, or of the one named. An unknown name is ErrUnknown.
func (c *Client) PodLogs(ctx context.Context, namespace string, tail int, name string) (*Logs, error) {
	infos, err := c.PodInfos(ctx, namespace)
	if err != nil {
		return nil, err
	}
	is := func(i PodInfo) bool { return i.Name == name }
	if name != "" && !slices.ContainsFunc(infos, is) { // maybe it is newer than the list
		c.mu.Lock()
		delete(c.listed, namespace)
		c.mu.Unlock()
		if infos, err = c.PodInfos(ctx, namespace); err != nil {
			return nil, err
		}
	}
	if len(infos) == 0 {
		return &Logs{Note: "No running pod yet."}, nil
	}
	read := infos
	if name != "" { // only names from the list ever reach the log API
		i := slices.IndexFunc(infos, is)
		if i < 0 {
			return nil, ErrUnknown
		}
		read = infos[i : i+1]
	}
	out := &Logs{Pods: infos}
	for _, i := range read {
		out.Sections = append(out.Sections, c.section(ctx, namespace, i, tail))
	}
	if len(out.Sections) == 1 {
		s := out.Sections[0]
		out.Pod, out.Lines, out.Note = s.Pod, s.Lines, s.Note
		return out, nil
	}
	for _, s := range out.Sections {
		out.Lines = append(out.Lines, "=== pod "+s.Pod+" ===")
		if len(s.Lines) == 0 {
			out.Lines = append(out.Lines, "("+cmp.Or(s.Note, "no output")+")")
		}
		out.Lines = append(out.Lines, s.Lines...)
	}
	return out, nil
}

func (c *Client) section(ctx context.Context, namespace string, p PodInfo, tail int) Section {
	s := Section{Pod: p.Name, Restarts: p.restarts}
	now, err := c.log(ctx, namespace, p.Name, container, LogOptions{Tail: tail})
	if p.restarts > 0 {
		if prev, _ := c.log(ctx, namespace, p.Name, container, LogOptions{Tail: min(tail, previousTail), Previous: true}); len(prev) > 0 {
			s.Lines = append(append([]string{fmt.Sprintf("--- previous container (before restart #%d), last %d lines ---", p.restarts, len(prev))}, prev...), "--- current container ---")
		}
	}
	s.Lines = append(s.Lines, now...)
	if err != nil {
		s.Note = "The container hasn't started yet, so there are no logs."
	} else if len(s.Lines) == 0 {
		s.Note = "The container hasn't printed anything yet."
	}
	return s
}

// LogOptions select a part of a log.
type LogOptions struct {
	Tail, Since int // lines; seconds, or 0
	Previous    bool
	Bytes       int64
}

func (c *Client) log(ctx context.Context, namespace, pod, container string, o LogOptions) ([]string, error) {
	q := url.Values{"container": {container}, "tailLines": {strconv.Itoa(o.Tail)}}
	if o.Previous {
		q.Set("previous", "true")
	}
	if o.Since > 0 {
		q.Set("sinceSeconds", strconv.Itoa(o.Since))
	}
	if o.Bytes > 0 {
		q.Set("limitBytes", strconv.FormatInt(o.Bytes, 10))
	}
	body, err := c.do(ctx, http.MethodGet, address("Pod", namespace, pod)+"/log", q, "", nil)
	if err != nil {
		slog.InfoContext(ctx, "reading a pod's log failed", "namespace", namespace, "pod", pod, "previous", o.Previous, "error", err)
		return nil, err
	}
	defer body.Close()
	return lines(body)
}

// lines splits a log where Python's splitlines does, and cuts each line. It never holds more than it returns, however long
// the lines of an app are.
func lines(r io.Reader) ([]string, error) {
	out := []string{}
	in, line, n, cr, some := bufio.NewReader(r), strings.Builder{}, 0, false, false
	end := func() {
		out = append(out, line.String())
		line.Reset()
		n, some = 0, false
	}
	for {
		c, _, err := in.ReadRune()
		if err != nil {
			if some {
				end()
			}
			if err == io.EOF {
				err = nil
			}
			return out, err
		}
		switch {
		case c == '\n' && cr: // the second half of \r\n
		case c == '\n' || c == '\r' || c == '\v' || c == '\f' || c >= 0x1c && c <= 0x1e || c == 0x85 || c == 0x2028 || c == 0x2029:
			end()
		default:
			if some = true; n < lineMax {
				line.WriteRune(c)
				n++
			}
		}
		cr = c == '\r'
	}
}

// PodEvent is something Kubernetes noted about a pod.
type PodEvent struct {
	At                    time.Time
	Type, Reason, Message string
	Count                 int64
}

// PodEvents are the notes about a pod of an app, the oldest first.
func (c *Client) PodEvents(ctx context.Context, namespace, name string) ([]PodEvent, error) {
	if !isApp(namespace) {
		return nil, errOutside
	}
	pods, err := c.ofApp(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(pods, func(p pod) bool { return p.Metadata.Name == name }) {
		return nil, ErrUnknown
	}
	var l list[struct {
		Metadata                 meta
		InvolvedObject           struct{ Name string }
		LastTimestamp, EventTime stamp
		Type, Reason, Message    string
		Count                    int64
	}]
	if err := c.get(ctx, "/api/v1/namespaces/"+url.PathEscape(namespace)+"/events", url.Values{"fieldSelector": {"involvedObject.name=" + name}}, &l); err != nil {
		return nil, err
	}
	out := []PodEvent{}
	for _, e := range l.Items {
		if e.InvolvedObject.Name == name {
			out = append(out, PodEvent{firstTime(e.LastTimestamp, e.EventTime, e.Metadata.CreationTimestamp), e.Type, e.Reason, e.Message, max(e.Count, 1)})
		}
	}
	slices.SortStableFunc(out, func(a, b PodEvent) int { return a.At.Compare(b.At) })
	return out, nil
}
