package kube

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"
)

const jobLabel = "picopaas.io/job" // "cron" or "run"

var jobsOnly = url.Values{"labelSelector": {jobLabel}}

// ref is the row that a job belongs to, or 0.
func (m *meta) ref() int64 {
	n, _ := strconv.ParseInt(m.Labels["picopaas.io/job-id"], 10, 64)
	return n
}

// CronJob is a scheduled job of an app as the cluster has it.
type CronJob struct {
	Name    string
	Ref     int64
	Suspend bool
}

func (c *Client) CronJobs(ctx context.Context, namespace string) ([]CronJob, error) {
	if !isApp(namespace) {
		return nil, errOutside
	}
	var l list[struct {
		Metadata meta
		Spec     struct{ Suspend bool }
	}]
	err := c.get(ctx, address("CronJob", namespace, ""), jobsOnly, &l)
	out := make([]CronJob, len(l.Items))
	for i, j := range l.Items {
		out[i] = CronJob{j.Metadata.Name, j.Metadata.ref(), j.Spec.Suspend}
	}
	return out, err
}

// Job is one run of a scheduled job, or a command that runs once.
type Job struct {
	Name, Kind                 string // "cron" or "run"
	Ref                        int64
	Created, Started, Finished time.Time
	Phase, Reason              string // pending, running, succeeded, failed; why it failed
	ExitCode                   *int64
}

// Jobs lists the runs in an app's namespace, the newest first.
func (c *Client) Jobs(ctx context.Context, namespace string) ([]Job, error) {
	if !isApp(namespace) {
		return nil, errOutside
	}
	var l list[struct {
		Metadata meta
		Status   struct {
			Active, Succeeded         int64
			StartTime, CompletionTime stamp
			Conditions                []condition
		}
	}]
	if err := c.get(ctx, address("Job", namespace, ""), jobsOnly, &l); err != nil {
		return nil, err
	}
	out, failed := make([]Job, len(l.Items)), false
	for i, o := range l.Items {
		var done bool
		var bad *condition
		for k := range o.Status.Conditions {
			if c := &o.Status.Conditions[k]; c.Status == "True" {
				done = done || c.Type == "Complete"
				if c.Type == "Failed" {
					bad = c
				}
			}
		}
		j := Job{Name: o.Metadata.Name, Kind: o.Metadata.Labels[jobLabel], Ref: o.Metadata.ref(), Phase: "pending",
			Created: o.Metadata.CreationTimestamp.time(), Started: o.Status.StartTime.time(), Finished: o.Status.CompletionTime.time()}
		if bad != nil && o.Status.CompletionTime == "" {
			j.Finished = bad.LastTransitionTime.time()
		}
		switch {
		case done || o.Status.Succeeded > 0:
			j.Phase = "succeeded"
		case bad != nil:
			j.Phase, j.Reason, failed = "failed", cmp.Or(bad.Reason, "Failed"), true
		case o.Status.Active > 0:
			j.Phase = "running"
		}
		out[i] = j
	}
	if failed { // its pod knows more
		pods, err := c.pods(ctx, namespace, jobLabel)
		if err != nil {
			return nil, err
		}
		for _, p := range pods {
			t := p.ended()
			i := slices.IndexFunc(out, func(j Job) bool { return j.Name == p.Metadata.Labels["job-name"] && j.Phase == "failed" })
			if t == nil || t.ExitCode == nil || i < 0 {
				continue
			}
			out[i].ExitCode, out[i].Reason = t.ExitCode, fmt.Sprintf("exit code %d", *t.ExitCode)
			if t.Reason == "OOMKilled" {
				out[i].Reason = t.Reason
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Job) int { return b.Created.Compare(a.Created) })
	return out, nil
}

// ended is how the app's container in a job pod ended.
func (p *pod) ended() *terminated {
	for _, s := range p.Status.ContainerStatuses {
		if s.Name != container {
			continue
		}
		if t := cmp.Or(s.State.Terminated, s.LastState.Terminated); t != nil {
			return t
		}
	}
	return nil
}

// JobLogs are the last lines of a job's newest pod. An unknown job is ErrUnknown.
func (c *Client) JobLogs(ctx context.Context, namespace, job string, tail int) ([]string, error) {
	if !isApp(namespace) {
		return nil, errOutside
	}
	pods, err := c.pods(ctx, namespace, "job-name="+job)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		all, err := c.Jobs(ctx, namespace)
		if err == nil && !slices.ContainsFunc(all, func(j Job) bool { return j.Name == job }) {
			err = ErrUnknown
		}
		return []string{}, err
	}
	slices.SortStableFunc(pods, func(a, b pod) int { return cmp.Compare(a.Metadata.CreationTimestamp, b.Metadata.CreationTimestamp) })
	out, err := c.log(ctx, namespace, pods[len(pods)-1].Metadata.Name, container, LogOptions{Tail: tail})
	if err != nil { // it hasn't started
		return []string{}, nil
	}
	return out, nil
}
