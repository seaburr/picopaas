// Package backup copies the data of apps, and the platform's own database, into encrypted restic repositories, and brings it
// back. Port of app/backups.py, app/platform_backup.py, app/backup_sweeper.py, app/volume_stat.py and app/providers/backup.py.
//
// A request only queues a run. Everything that touches the cluster happens in Tick, which one process at a time calls every
// minute: it starts a Kubernetes job for each run, with the secrets it needs in a Secret of its own, and stores how it ended.
package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/s3"
)

const (
	Namespace  = "picopaas-backup" // of all jobs but the ones that read an app's volume
	volumePath = "/volume"
	jobLabel   = "picopaas.io/backup"
	runLabel   = "picopaas.io/backup-run"
	jobUser    = 10001
)

// Job is what a run needs the cluster to do. Env has credentials: it goes nowhere but into the job's Secret.
type Job struct {
	Name       string
	RunID      int64
	Namespace  string
	Env        map[string]string
	ScratchMiB int64 // of disk space at /work, 0 for none
	Volume     *Volume
	Deadline   time.Duration
}

// Volume is the volume that a job reads, in the namespace of its app and within the app's limits.
type Volume struct {
	Claim  string
	User   int64  // who the app runs as, so that the job can read its files
	Beside string // the app whose pod has the volume now: only that node can mount it. "" = none
	manifests.BackupPod
}

// Ended says how a job is doing. Result is what the job reported, and Error is a text of its script, not of a program.
type Ended struct {
	State  string // running, succeeded, failed or missing
	Result pyjson.Obj
	Error  string
}

// Swept counts what was left behind by jobs and is gone now.
type Swept struct{ Jobs, Pods, Secrets int }

// Runner runs jobs and handles the files that they make.
type Runner interface {
	Start(ctx context.Context, j *Job) error
	Status(ctx context.Context, namespace, name string) (Ended, error)
	Cleanup(ctx context.Context, namespace, name string) error
	// AllowStore lets the jobs reach the bucket where that has an address inside the platform's network.
	AllowStore(ctx context.Context) error
	// SweepSecrets deletes the Secrets of jobs that aren't active.
	SweepSecrets(ctx context.Context, namespace string, active map[string]bool) (int, error)
	// SweepOrphans deletes everything of jobs that aren't active, if it's old enough, up to a number of objects.
	SweepOrphans(ctx context.Context, namespaces []string, active map[string]bool, age time.Duration, most int) (Swept, error)

	Link(ctx context.Context, key, name string, expires time.Duration) (string, error)
	DeleteExports(ctx context.Context, keys []string) error
	SweepExports(ctx context.Context, age time.Duration) (gone []string, err error)
	AbortUploads(ctx context.Context, age time.Duration, most int) (int, error)
	Repositories(ctx context.Context) (apps []int64, err error)
}

type object = manifests.M

// manifestsOf are the Secret and the Job for a run.
func manifestsOf(j *Job, image string) (secret, job object) {
	meta := func() object {
		return object{"name": j.Name, "namespace": j.Namespace, "labels": object{jobLabel: "1", runLabel: strconv.FormatInt(j.RunID, 10)}}
	}
	data := object{}
	for k, v := range j.Env {
		data[k] = v
	}
	secret = object{"apiVersion": "v1", "kind": "Secret", "metadata": meta(), "type": "Opaque", "stringData": data}

	size, temporary := manifests.BackupPod{CPUM: 200, MemMi: 320, EphemeralMi: 200, CPURequestM: 50, MemRequestMi: 128, EphemeralRequestMi: 64}, int64(200)
	if j.Volume != nil {
		size = j.Volume.BackupPod
		temporary = size.EphemeralMi
	}
	mi := func(n int64) string { return fmt.Sprintf("%dMi", n) }
	limits := object{"cpu": fmt.Sprintf("%dm", size.CPUM), "memory": mi(size.MemMi), "ephemeral-storage": mi(size.EphemeralMi)}
	mounts := []any{object{"name": "tmp", "mountPath": "/tmp"}}
	volumes := []any{object{"name": "tmp", "emptyDir": object{"sizeLimit": mi(temporary)}}}
	if j.ScratchMiB > 0 {
		limits["ephemeral-storage"] = mi(200 + j.ScratchMiB)
		mounts = append(mounts, object{"name": "work", "mountPath": "/work"})
		volumes = append(volumes, object{"name": "work", "emptyDir": object{"sizeLimit": mi(j.ScratchMiB)}})
	}
	security := object{"runAsNonRoot": true, "runAsUser": int64(jobUser), "runAsGroup": int64(jobUser), "fsGroup": int64(jobUser), "seccompProfile": object{"type": "RuntimeDefault"}}
	container := object{"name": "backup", "image": image, "envFrom": []any{object{"secretRef": object{"name": j.Name}}},
		"securityContext": object{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": object{"drop": []any{"ALL"}}},
		"resources": object{"limits": limits,
			"requests": object{"cpu": fmt.Sprintf("%dm", size.CPURequestM), "memory": mi(size.MemRequestMi), "ephemeral-storage": mi(size.EphemeralRequestMi)}}}
	pod := object{"restartPolicy": "Never", "automountServiceAccountToken": false, "enableServiceLinks": false}
	if v := j.Volume; v == nil {
		pod["serviceAccountName"] = "backup-job"
	} else {
		group := int64(config.VolumeGroup)
		security["runAsUser"], security["runAsGroup"], security["fsGroup"] = v.User, group, group
		mounts = append(mounts, object{"name": "data", "mountPath": volumePath, "readOnly": true})
		volumes = append(volumes, object{"name": "data", "persistentVolumeClaim": object{"claimName": v.Claim, "readOnly": true}})
		container["env"] = []any{object{"name": "GOMEMLIMIT", "value": fmt.Sprintf("%dMiB", v.MemMi*8/10)}}
		if v.Beside != "" {
			pod["affinity"] = object{"podAffinity": object{"requiredDuringSchedulingIgnoredDuringExecution": []any{object{
				"labelSelector": object{"matchLabels": object{"app": v.Beside}}, "topologyKey": "kubernetes.io/hostname"}}}}
		}
	}
	container["volumeMounts"] = mounts
	pod["securityContext"], pod["containers"], pod["volumes"] = security, []any{container}, volumes
	job = object{"apiVersion": "batch/v1", "kind": "Job", "metadata": meta(), "spec": object{
		"backoffLimit": int64(0), "activeDeadlineSeconds": int64(j.Deadline / time.Second), "ttlSecondsAfterFinished": int64(3600),
		"template": object{"metadata": object{"labels": meta()["labels"]}, "spec": pod}}}
	return secret, job
}

const (
	saysResult    = "PICOPAAS_RESULT "
	saysError     = "PICOPAAS_ERROR "
	saysForgotten = "PICOPAAS_FORGOTTEN " // the ids of the snapshots that the retention rules removed
)

var fullID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// report reads the end of what a job wrote. The last result and the last error count.
func report(lines []string) (result pyjson.Obj, failure string) {
	var forgotten []string
	for _, l := range lines {
		if ids, ok := strings.CutPrefix(l, saysForgotten); ok {
			for id := range strings.FieldsSeq(ids) {
				if fullID.MatchString(id) && !slices.Contains(forgotten, id) {
					forgotten = append(forgotten, id)
				}
			}
		} else if doc, ok := strings.CutPrefix(l, saysResult); ok {
			if v, err := pyjson.Unmarshal([]byte(doc)); err == nil {
				result, _ = v.(pyjson.Obj)
			}
		} else if text, ok := strings.CutPrefix(l, saysError); ok {
			failure = strings.TrimSpace(text)
		}
	}
	if len(forgotten) > 0 && result != nil {
		result = append(result, pyjson.KV{K: "forgotten", V: forgotten})
	}
	return result, failure
}

// Cluster is the Runner for a real cluster and a real bucket.
type Cluster struct {
	Kube   *kube.Client
	Config *config.Config
	Policy func(ctx context.Context) (rule object, ok bool) // how to reach the bucket; !ok = there's nothing to allow

	allowed string
}

func (c *Cluster) Start(ctx context.Context, j *Job) error {
	secret, job := manifestsOf(j, c.Config.Work.Backup.Image)
	if err := c.Kube.Create(ctx, secret); err != nil {
		return fmt.Errorf("creating the Secret: %w", err)
	}
	if err := c.Kube.Create(ctx, job); err != nil {
		again, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		return errors.Join(fmt.Errorf("creating the Job: %w", err), c.Kube.Delete(again, "Secret", j.Namespace, j.Name)) // no credentials without a job
	}
	return nil
}

func (c *Cluster) Status(ctx context.Context, namespace, name string) (Ended, error) {
	s, err := c.Kube.BackupJob(ctx, namespace, name)
	if err != nil {
		return Ended{}, err
	}
	return endedOf(s.State, s.Output, s.Late), nil
}

// endedOf is what a job's state and the end of its output say. late: it ran out of time.
func endedOf(state string, output []string, late bool) Ended {
	out := Ended{State: state}
	result, failure := report(output)
	switch {
	case state == "succeeded":
		out.Result = result
	case state != "failed":
	case failure != "":
		out.Error = failure
	case late:
		out.Error = tooLong
	default:
		out.Error = "the backup job failed"
	}
	return out
}

func (c *Cluster) Cleanup(ctx context.Context, namespace, name string) error {
	return errors.Join(c.Kube.Delete(ctx, "Job", namespace, name), c.Kube.Delete(ctx, "Secret", namespace, name))
}

func (c *Cluster) AllowStore(ctx context.Context) error {
	rule, ok := c.Policy(ctx)
	if !ok {
		return nil
	}
	doc, err := pyjson.Marshal(rule, pyjson.Sorted)
	if err != nil || string(doc) == c.allowed {
		return err
	}
	if err := c.Kube.Apply(ctx, []any{object{"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": object{"name": "allow-egress-spaces", "namespace": Namespace},
		"spec": object{"podSelector": object{}, "policyTypes": []any{"Egress"}, "egress": []any{rule}}}}); err != nil {
		return err
	}
	c.allowed = string(doc)
	return nil
}

func (c *Cluster) SweepSecrets(ctx context.Context, namespace string, active map[string]bool) (n int, err error) {
	all, err := c.Kube.BackupObjects(ctx, "Secret", namespace)
	for _, s := range all {
		if !active[s.Name] {
			if err := c.Kube.Delete(ctx, "Secret", namespace, s.Name); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, err
}

func (c *Cluster) SweepOrphans(ctx context.Context, namespaces []string, active map[string]bool, age time.Duration, most int) (out Swept, err error) {
	before := time.Now().Add(-age)
	for _, ns := range namespaces {
		for _, k := range []struct {
			kind string
			n    *int
		}{{"Job", &out.Jobs}, {"Secret", &out.Secrets}, {"Pod", &out.Pods}} {
			all, failed := c.Kube.BackupObjects(ctx, k.kind, ns)
			for _, o := range all {
				if active[o.Job] || active[o.Name] || o.Created.IsZero() || o.Created.After(before) {
					continue
				}
				if out.Jobs+out.Secrets+out.Pods >= most {
					return out, err
				}
				if failed = c.Kube.Delete(ctx, k.kind, ns, o.Name); failed != nil {
					break
				}
				*k.n++
			}
			if failed != nil { // the other namespaces may be fine
				err = errors.Join(err, fmt.Errorf("sweeping %ss in %s: %w", k.kind, ns, failed))
			}
		}
	}
	return out, err
}

func (c *Cluster) bucket() (*s3.Client, *config.Backup) {
	b := &c.Config.Work.Backup
	return &s3.Client{Endpoint: c.Config.Work.BackupEndpoint, Region: b.SignRegion, KeyID: b.KeyID, Secret: b.Secret, PathStyle: b.PathStyle, HTTP: &http.Client{Timeout: time.Minute}}, b
}

func (c *Cluster) Link(_ context.Context, key, name string, expires time.Duration) (string, error) {
	s, b := c.bucket()
	return s.PresignFile(b.Bucket, key, name, expires)
}

var errUnsafe = errors.New("the folder for exports overlaps with the repositories")

const deleteAtOnce = 500

func (c *Cluster) DeleteExports(ctx context.Context, keys []string) error {
	s, b := c.bucket()
	if !b.ExportsSafe() {
		return errUnsafe
	}
	var all []s3.Object
	for _, k := range keys {
		if !strings.HasPrefix(k, config.ExportPrefix) || strings.Contains(k, "..") {
			return errors.New("not an export: " + strconv.Quote(k))
		}
		all = append(all, s3.Object{Key: k})
	}
	for some := range slices.Chunk(all, deleteAtOnce) {
		if failed, err := s.Delete(ctx, b.Bucket, some); err != nil {
			return err
		} else if failed > 0 {
			return fmt.Errorf("%d exports could not be deleted", failed)
		}
	}
	return nil
}

func (c *Cluster) SweepExports(ctx context.Context, age time.Duration) ([]string, error) {
	s, b := c.bucket()
	if !b.ExportsSafe() {
		return nil, errUnsafe
	}
	before, old := time.Now().Add(-age), []string(nil)
	for after := ""; ; {
		found, next, err := s.List(ctx, b.Bucket, config.ExportPrefix, after)
		if err != nil {
			return nil, err
		}
		for _, o := range found {
			if o.LastModified.Before(before) {
				old = append(old, o.Key)
			}
		}
		if after = next; after == "" {
			return old, c.DeleteExports(ctx, old)
		}
	}
}

func (c *Cluster) AbortUploads(ctx context.Context, age time.Duration, most int) (n int, err error) {
	s, b := c.bucket()
	if !b.ExportsSafe() {
		return 0, errUnsafe
	}
	before := time.Now().Add(-age)
	for _, prefix := range []string{config.ExportPrefix, b.Folder()} {
		all, err := s.Uploads(ctx, b.Bucket, prefix)
		if err != nil {
			return n, err
		}
		for _, u := range all {
			if n >= most {
				return n, nil
			}
			if u.Initiated.Before(before) {
				if err := s.Abort(ctx, b.Bucket, u); err != nil {
					return n, err
				}
				n++
			}
		}
	}
	return n, nil
}

func (c *Cluster) Repositories(ctx context.Context) (apps []int64, err error) {
	s, b := c.bucket()
	names, err := s.Folders(ctx, b.Bucket, b.Repositories())
	for _, n := range names {
		if id, err := strconv.ParseInt(n, 10, 32); err == nil { // an id has no more bits
			apps = append(apps, id)
		}
	}
	return apps, err
}

// logged notes what failed where the work goes on without it.
func logged(what string, err error, args ...any) {
	if err != nil {
		slog.Warn("backups: "+what+" failed", append(args, "err", err)...)
	}
}
