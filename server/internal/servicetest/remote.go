package servicetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/seaburr/picopaas/server/internal/backup"
	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/notify"
	"github.com/seaburr/picopaas/server/internal/objectstore"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/registry"
)

// Remote is the address of the fakes in a Python test (server/parity/pytest_go.py). They stay in that process, so the test can
// set them up and look at them as it always did.
type Remote string

func (r Remote) ask(ctx context.Context, service, method string, into any, args ...any) error {
	body, err := json.Marshal(map[string]any{"service": service, "method": method, "args": append([]any{}, args...)})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, string(r), bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	out := struct {
		Result  any
		Error   string
		Unknown bool
	}{Result: into}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	if out.Unknown {
		return kube.ErrUnknown
	}
	if out.Error != "" {
		return errors.New(out.Error)
	}
	return nil
}

func (r Remote) PodInfos(ctx context.Context, namespace string) (out []kube.PodInfo, err error) {
	return out, r.ask(ctx, "kube", "pod_infos", &out, namespace)
}

func (r Remote) PodLogs(ctx context.Context, namespace string, tail int, pod string) (*kube.Logs, error) {
	out := &kube.Logs{}
	var name any
	if pod != "" {
		name = pod
	}
	return out, r.ask(ctx, "kube", "pod_logs", out, namespace, tail, name)
}

func (r Remote) PodEvents(ctx context.Context, namespace, pod string) (out []kube.PodEvent, err error) {
	return out, r.ask(ctx, "kube", "pod_events", &out, namespace, pod)
}

func (r Remote) PlatformPods(ctx context.Context) (out []kube.PlatformPod, err error) {
	return out, r.ask(ctx, "kube", "platform_pods", &out)
}

func (r Remote) PlatformLog(ctx context.Context, namespace, pod, container string, o kube.LogOptions) (out []string, err error) {
	var since any
	if o.Since > 0 {
		since = o.Since
	}
	return out, r.ask(ctx, "kube", "platform_log", &out, namespace, pod, container, o.Tail, since, o.Previous)
}

func (r Remote) Digest(ctx context.Context, ref string, _ *registry.Login) (out string, err error) {
	return out, r.ask(ctx, "registry", "resolve_digest", &out, ref)
}

func (r Remote) Inspect(ctx context.Context, ref string, _ *registry.Login) (out registry.Info, err error) {
	return out, r.ask(ctx, "registry", "inspect", &out, ref)
}

// --- the cluster's jobs, for the reconciler ---

func (r Remote) Apply(ctx context.Context, objects []any) error {
	out := make([]json.RawMessage, len(objects))
	for i, o := range objects {
		doc, err := pyjson.Marshal(o, pyjson.Default)
		if err != nil {
			return err
		}
		out[i] = doc
	}
	return r.ask(ctx, "kube", "apply", nil, out)
}

func (r Remote) Delete(ctx context.Context, kind, namespace, name string) error {
	return r.ask(ctx, "kube", "delete_"+strings.ToLower(kind), nil, namespace, name)
}

func (r Remote) UsedLimits(ctx context.Context, namespace string) (out kube.Used, err error) {
	return out, r.ask(ctx, "kube", "get_used_limits", &out, namespace)
}

func (r Remote) CronJobs(ctx context.Context, namespace string) (out []kube.CronJob, err error) {
	return out, r.ask(ctx, "kube", "list_cronjobs", &out, namespace)
}

func (r Remote) Jobs(ctx context.Context, namespace string) (out []kube.Job, err error) {
	return out, r.ask(ctx, "kube", "list_jobs", &out, namespace)
}

func (r Remote) JobLogs(ctx context.Context, namespace, job string, tail int) (out []string, err error) {
	return out, r.ask(ctx, "kube", "job_logs", &out, namespace, job, tail)
}

// Process asks the test's image processor.
func (r Remote) Process(ctx context.Context, data []byte, family string) (*kaisen.Image, error) {
	out := struct {
		kaisen.Image
		Code, Text string
	}{}
	if err := r.ask(ctx, "images", "process", &out, data, family); err != nil {
		return nil, err
	}
	if out.Code != "" {
		return nil, &kaisen.ImageError{Code: out.Code, Text: out.Text}
	}
	return &out.Image, nil
}

// Notify sends through the test's notifier.
func (r Remote) Notify() notify.Client { return remoteChannels{r} }

type remoteChannels struct{ r Remote }

func (c remoteChannels) Resolve(ctx context.Context, host string) (out []netip.Addr, err error) {
	return out, c.r.ask(ctx, "resolver", "resolve", &out, host)
}

func (c remoteChannels) Post(ctx context.Context, address string, body []byte, headers map[string]string) (status int, err error) {
	err = c.r.ask(ctx, "notifier", "post", &status, address, string(body), headers)
	for _, known := range []error{notify.ErrTimeout, notify.ErrUnreachable} {
		if err != nil && strings.HasSuffix(err.Error(), known.Error()) {
			return 0, known
		}
	}
	return status, err
}

// Databases asks the test's fake for the server's engine.
func (r Remote) Databases(on dbadmin.Server) dbadmin.Admin {
	return remoteDB{r: r, engine: on.Engine, on: on}
}

type remoteDB struct {
	dbadmin.Admin
	r      Remote
	engine string
	on     dbadmin.Server
}

// Ping asks the test's checker, whose errors end with the reason.
func (d remoteDB) Ping(ctx context.Context) error {
	var ca any
	if d.on.CA != "" {
		ca = d.on.CA
	}
	err := d.r.ask(ctx, "checker", "check", nil, map[string]any{"engine": d.engine, "host": d.on.Host, "port": d.on.Port, "user": d.on.User, "password": d.on.Password, "ca_cert": ca,
		"flavor": d.on.Flavor})
	if err == nil {
		return nil
	}
	_, why, _ := strings.Cut(err.Error(), fmt.Sprintf(" as %s: ", d.on.User))
	return dbadmin.Refusal(why)
}

var mysqlCode = regexp.MustCompile(`\(mysql error (\d+)\)`)

// Health asks the test's server, whose errors may have a number in their text.
func (d remoteDB) Health(ctx context.Context) (*dbadmin.Health, error) {
	out := &dbadmin.Health{}
	err := d.r.ask(ctx, d.engine, "server_health", out)
	if err == nil {
		return out, nil
	}
	if code := mysqlCode.FindStringSubmatch(err.Error()); code != nil {
		n, _ := strconv.Atoi(code[1])
		return nil, &mysql.MySQLError{Number: uint16(n), Message: err.Error()}
	}
	return nil, err
}

func (d remoteDB) SetPassword(ctx context.Context, app int64, password string) error {
	return d.r.ask(ctx, d.engine, "set_password", nil, app, password)
}

func (d remoteDB) SetConnections(ctx context.Context, app, limit int64) error {
	return d.r.ask(ctx, d.engine, "set_user_connection_limit", nil, app, limit)
}

func (d remoteDB) Size(ctx context.Context, app int64) (n int64, err error) {
	return n, d.r.ask(ctx, d.engine, "db_size_bytes", &n, app)
}

func (d remoteDB) Freeze(ctx context.Context, app int64, password string, locked bool) (*dbadmin.Ended, error) {
	out := &dbadmin.Ended{}
	return out, d.r.ask(ctx, d.engine, "freeze", out, app, password, locked)
}

func (d remoteDB) Unfreeze(ctx context.Context, app int64) error {
	return d.r.ask(ctx, d.engine, "set_read_only", nil, app, false)
}

// Backups signs links as the test's runner does. Requests need nothing else of it.
func (r Remote) Backups() backup.Runner { return remoteRunner{r: r} }

type remoteRunner struct {
	backup.Runner
	r Remote
}

func (b remoteRunner) Link(ctx context.Context, key, name string, expires time.Duration) (out string, err error) {
	return out, b.r.ask(ctx, "runner", "presign_export", &out, key, int64(expires/time.Second), name)
}

func (b remoteRunner) DeleteExports(ctx context.Context, keys []string) error {
	return b.r.ask(ctx, "runner", "delete_exports", nil, keys)
}

// Snapshot asks the test's cluster.
func (r Remote) Snapshot(ctx context.Context) (*kube.Snapshot, error) {
	out := &kube.Snapshot{}
	return out, r.ask(ctx, "kube", "cluster_snapshot", out)
}

// Store asks the test's object store.
func (r Remote) Store() objectstore.Store { return remoteStore{r: r} }

type remoteStore struct {
	objectstore.Store
	r Remote
}

func (o remoteStore) Size(ctx context.Context, app int64) (n int64, err error) {
	return n, o.r.ask(ctx, "store", "bucket_size_bytes", &n, app)
}

func (o remoteStore) Usage(ctx context.Context, app int64) (*objectstore.Usage, error) {
	out := &objectstore.Usage{}
	return out, o.r.ask(ctx, "store", "usage", out, app)
}

func (o remoteStore) DeleteObjects(ctx context.Context, app int64, prefix string, limit int) (int, bool, error) {
	var out struct {
		Deleted   int
		Truncated bool
	}
	err := o.r.ask(ctx, "store", "delete_objects", &out, app, prefix, limit)
	return out.Deleted, out.Truncated, err
}

func (o remoteStore) Presign(ctx context.Context, app int64, method, key string, size int64, expires time.Duration) (string, error) {
	var out struct{ URL string }
	var length any
	if size > 0 {
		length = size
	}
	err := o.r.ask(ctx, "store", "presign", &out, app, method, key, int64(expires.Seconds()), length)
	return out.URL, err
}

func (o remoteStore) SetReadOnly(ctx context.Context, app int64, on bool) (out *objectstore.Creds, err error) {
	return out, o.r.ask(ctx, "store", "set_read_only", &out, app, on)
}

func (o remoteStore) Rotate(ctx context.Context, app int64, current string) (*objectstore.Creds, error) {
	out := &objectstore.Creds{}
	return out, o.r.ask(ctx, "store", "rotate_key", out, app, current)
}

func (o remoteStore) RevokeOthers(ctx context.Context, app int64, keep string, wait time.Duration) error {
	return o.r.ask(ctx, "store", "revoke_other_keys", nil, app, keep, int64(wait.Seconds()))
}

func (o remoteStore) DeleteKey(ctx context.Context, id string) error {
	return o.r.ask(ctx, "store", "delete_key", nil, id)
}

// both reads one answer into two values: what was asked for, and why it wasn't given.
type both struct{ a, b any }

func (x *both) UnmarshalJSON(raw []byte) error {
	return errors.Join(json.Unmarshal(raw, x.a), json.Unmarshal(raw, x.b))
}
