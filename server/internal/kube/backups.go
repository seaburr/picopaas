package kube

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

const (
	backupLabel     = "picopaas.io/backup"
	backupContainer = "backup"
	backupLines     = 20
)

// Create makes an object that must not exist yet.
func (c *Client) Create(ctx context.Context, o map[string]any) error {
	meta := o["metadata"].(map[string]any)
	ns, _ := meta["namespace"].(string)
	body, err := pyjson.Marshal(o, pyjson.Default)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPost, address(o["kind"].(string), ns, ""), url.Values{"fieldManager": {manager}}, "application/json", body)
	if err == nil {
		resp.Close()
	}
	return err
}

// BackupState is how a backup job is doing: running, succeeded, failed or missing. Output is the end of what it wrote, once it
// has ended, and Late says that it ran out of time.
type BackupState struct {
	State  string
	Late   bool
	Output []string
}

// BackupJob looks at one backup job.
func (c *Client) BackupJob(ctx context.Context, namespace, name string) (BackupState, error) {
	if name == "" {
		return BackupState{State: "missing"}, nil
	}
	var j struct {
		Status struct {
			Succeeded  int64
			Conditions []condition
		}
	}
	err := c.get(ctx, address("Job", namespace, name), nil, &j)
	if IsMissing(err) {
		return BackupState{State: "missing"}, nil
	}
	if err != nil {
		return BackupState{}, err
	}
	out := BackupState{State: "running"}
	if j.Status.Succeeded > 0 {
		out.State = "succeeded"
	} else {
		for _, c := range j.Status.Conditions {
			if c.Type == "Failed" && c.Status == "True" {
				out.State, out.Late = "failed", c.Reason == "DeadlineExceeded"
				break
			}
		}
	}
	if out.State == "running" {
		return out, nil
	}
	pods, err := c.pods(ctx, namespace, "job-name="+name)
	if err != nil || len(pods) == 0 {
		return out, nil // how it ended is known all the same
	}
	out.Output, _ = c.log(ctx, namespace, newest(pods).Metadata.Name, backupContainer, LogOptions{Tail: backupLines})
	return out, nil
}

// BackupObject is a Job, Pod or Secret that belongs to a backup job.
type BackupObject struct {
	Name, Job string // Job is the name of the job, which its Secret shares
	Created   time.Time
}

// BackupObjects lists them, of one kind. A namespace that is gone, or that the platform may not look into, has none.
func (c *Client) BackupObjects(ctx context.Context, kind, namespace string) ([]BackupObject, error) {
	var l list[struct{ Metadata meta }]
	err := c.get(ctx, address(kind, namespace, ""), url.Values{"labelSelector": {backupLabel}}, &l)
	if e, ok := errors.AsType[*Error](err); ok && (e.Status == http.StatusNotFound || e.Status == http.StatusForbidden) {
		return nil, nil
	}
	out := make([]BackupObject, 0, len(l.Items))
	for _, o := range l.Items {
		m := &o.Metadata
		b := BackupObject{Name: m.Name, Job: m.Labels["job-name"], Created: m.CreationTimestamp.time()}
		if b.Job == "" {
			b.Job = m.Name
		}
		if m.Name != "" {
			out = append(out, b)
		}
	}
	return out, err
}
