package reconciler

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/notify"
	"github.com/seaburr/picopaas/server/internal/objectstore"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

// A step says what the services around the reconciler answer. server/parity/reconcile.py has the same ones in Python.
type step struct {
	Do        string
	Number    int
	Objects   map[string]kubetest.Object
	Fail      [][2]string // method, start of the path
	Broken    [][2]any    // call, app
	Addresses []string
	Sizes     map[string]int64
	Ended     map[string]struct {
		Listed, Killed, Failed int64
		ListFailed             bool `json:"list_failed"`
		Path                   string
	}
	NewKeys bool `json:"new_keys"`
	Images  map[string]struct {
		Digest, User string
		Size         int64
	}
	Answers map[string]any      // of notification channels, by address: a status, "timeout" or "unreachable"
	Names   map[string][]string // addresses by host
}

// services are database servers, an object store and a registry that note every call.
type services struct {
	step
	calls [][]any
	hook  func(call string, app int64) // runs in the middle of a call
}

var errRefused = errors.New("refused")

func (s *services) ask(call string, app int64, args ...any) error {
	s.calls = append(s.calls, append([]any{call, app}, args...))
	if s.hook != nil {
		s.hook(call, app)
	}
	for _, b := range s.Broken {
		if b[0] == call && fmt.Sprint(b[1]) == fmt.Sprint(app) {
			return errRefused
		}
	}
	return nil
}

func (s *services) deps(k *kubetest.Server) Deps {
	return Deps{Notify: channels{s}, Kube: kube.New(k.URL), Images: images{s}, Objects: buckets{s: s},
		Databases: func(on dbadmin.Server) dbadmin.Admin { return databases{s: s, on: on} },
		Resolve: func(context.Context, string) (out []netip.Addr, err error) {
			for _, a := range s.Addresses {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		}}
}

type databases struct {
	dbadmin.Admin
	s  *services
	on dbadmin.Server
}

func (d databases) ask(call string, app int64, args ...any) error {
	return d.s.ask(call, app, append([]any{d.on.Host, d.on.Password}, args...)...)
}
func (d databases) Create(_ context.Context, app int64) (string, error) {
	return fmt.Sprint("password", app), d.ask("create", app)
}
func (d databases) Drop(_ context.Context, app int64) error { return d.ask("drop", app) }
func (d databases) SetPassword(_ context.Context, app int64, p string) error {
	return d.ask("password", app, p)
}
func (d databases) SetConnections(_ context.Context, app, n int64) error {
	return d.ask("connections", app, n)
}
func (d databases) Size(_ context.Context, app int64) (int64, error) {
	return d.s.Sizes[strconv.FormatInt(app, 10)], d.ask("size", app)
}
func (d databases) Freeze(_ context.Context, app int64, p string, locked bool) (*dbadmin.Ended, error) {
	err := d.ask("freeze", app, p, locked)
	e, ok := d.s.Ended[strconv.FormatInt(app, 10)]
	if !ok {
		e.Path = "app-user"
	}
	return &dbadmin.Ended{Listed: e.Listed, Killed: e.Killed, Failed: e.Failed, ListFailed: e.ListFailed, Path: e.Path}, err
}
func (d databases) Unfreeze(_ context.Context, app int64) error { return d.ask("unfreeze", app) }

type buckets struct {
	objectstore.Store
	s *services
}

func (b buckets) creds(app int64) *objectstore.Creds {
	n := 0
	for _, c := range b.s.calls {
		if (c[0] == "bucket" || c[0] == "read-only") && c[1] == app {
			n++
		}
	}
	return &objectstore.Creds{Endpoint: "https://atl1.example.com", Region: "atl1", Bucket: fmt.Sprintf("pp-%d-x", app), KeyID: fmt.Sprintf("key%d-%d%d", app, b.s.Number, n), Secret: fmt.Sprintf("not-the-password%d-%d%d", app, b.s.Number, n)}
}
func (b buckets) Create(_ context.Context, app int64) (*objectstore.Creds, error) {
	err := b.s.ask("bucket", app)
	return b.creds(app), err
}
func (b buckets) Delete(_ context.Context, app int64) error { return b.s.ask("delete bucket", app) }
func (b buckets) Size(_ context.Context, app int64) (int64, error) {
	return b.s.Sizes[strconv.FormatInt(app, 10)], b.s.ask("bucket size", app)
}
func (b buckets) SetReadOnly(_ context.Context, app int64, on bool) (*objectstore.Creds, error) {
	if err := b.s.ask("read-only", app, on); err != nil || !b.s.NewKeys {
		return nil, err
	}
	return b.creds(app), nil
}
func (b buckets) Rotate(_ context.Context, app int64, current string) (*objectstore.Creds, error) {
	return b.creds(app), b.s.ask("rotate", app, current)
}
func (b buckets) RevokeOthers(_ context.Context, app int64, keep string, wait time.Duration) error {
	return b.s.ask("revoke", app, keep, int64(wait.Seconds()))
}
func (b buckets) DeleteKey(_ context.Context, id string) error { return b.s.ask("delete key", 0, id) }

type images struct{ s *services }

func (i images) look(call, ref string) (registry.Info, error) {
	err := i.s.ask(call, 0, ref)
	x, ok := i.s.Images[ref]
	if !ok {
		err = errRefused
	}
	return registry.Info{Digest: x.Digest, User: x.User, Size: x.Size}, err
}
func (i images) Digest(_ context.Context, ref string, _ *registry.Login) (string, error) {
	x, err := i.look("digest", ref)
	return x.Digest, err
}
func (i images) Inspect(_ context.Context, ref string, _ *registry.Login) (registry.Info, error) {
	return i.look("image", ref)
}

type channels struct{ s *services }

func (c channels) Resolve(_ context.Context, host string) (out []netip.Addr, err error) {
	for _, a := range c.s.Names[host] {
		out = append(out, netip.MustParseAddr(a))
	}
	return out, nil
}
func (c channels) Post(_ context.Context, address string, body []byte, headers map[string]string) (int, error) {
	if err := c.s.ask("post", 0, address, string(body), headers["X-PicoPaaS-Signature"] != ""); err != nil {
		return 0, err
	}
	switch a := c.s.Answers[address].(type) {
	case float64:
		return int(a), nil
	case string:
		return 0, map[string]error{"timeout": notify.ErrTimeout, "unreachable": notify.ErrUnreachable}[a]
	}
	return 200, nil
}

// TestParity answers server/parity/reconcile.py, one step for each line of input.
func TestParity(t *testing.T) {
	if os.Getenv("PARITY") == "" {
		t.Skip("run server/parity/run.sh")
	}
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.NotifyThrottle = time.Duration(cfg.NotifyThrottleMinutes) * time.Minute
	box, err := fernet.New(cfg.FernetKey)
	if err != nil {
		t.Fatal(err)
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<26)
	for in.Scan() {
		s := &services{}
		if err := json.Unmarshal(in.Bytes(), &s.step); err != nil {
			t.Fatal(err)
		}
		k := kubetest.New(t)
		for path, o := range s.Objects {
			k.Put(path, o)
		}
		k.Fail(func(method, path string) int {
			if strings.HasSuffix(path, "-pull") { // the secret of private images, which Python has none of
				return 404
			}
			if slices.ContainsFunc(s.Fail, func(f [2]string) bool { return f[0] == method && strings.HasPrefix(path, f[1]) }) {
				return 500
			}
			return 0
		})
		r := New(cfg, db, box, s.deps(k))
		do := map[string]func(context.Context) error{"pass": r.Pass, "databases": r.CheckDatabases, "buckets": r.CheckBuckets, "images": r.WatchImages, "notices": func(ctx context.Context) error {
			return errors.Join(r.Deliver(ctx), store.PurgeNotices(ctx, r.db, 7*24*time.Hour))
		}}[s.Do]
		if err := do(t.Context()); err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(map[string]any{"cluster": slices.DeleteFunc(k.Calls(), func(c string) bool { return strings.HasSuffix(c, "-pull") }), "calls": s.calls, "objects": k.All()})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println(string(out))
	}
}
