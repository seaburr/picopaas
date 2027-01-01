// Package servicetest stands in for the services that the platform works with, for tests and for the comparison with the
// Python server (server/parity). The server never uses it. Services keeps databases and buckets in memory the way Python's
// app/providers/fake.py does; Remote asks the fakes of a Python test.
package servicetest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/seaburr/picopaas/server/internal/backup"
	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/dbadmin"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/notify"
	"github.com/seaburr/picopaas/server/internal/objectstore"
)

// Picture is a file that the image service knows, and what it makes of it.
type Picture struct {
	Name          string
	Input, Data   []byte
	MIME          string
	Width, Height *int64
	Notes         []string
	Code, Text    string // why it refuses this one
}

// Services are a database server and an object store. They note each call that changes something.
type Services struct {
	Objects map[string]kubetest.Object // of the cluster
	Logs    map[string]string
	Sizes   map[string]int64            // of databases, by app
	Files   map[string]map[string]int64 // of buckets, by app and name
	Broken  []string                    // calls that fail, as "name app"
	Names   map[string][]string         // addresses, by host
	Refused map[string]string           // why a database server refuses us, by host
	Answers map[string]int              // statuses of notification channels by path, instead of 200; below 100 nothing answers

	Pictures []Picture

	Posted  []byte            `json:"-"` // the last message to a notification channel
	Headers map[string]string `json:"-"`

	mu    sync.Mutex
	calls []string
	only  map[int64]bool // buckets that can't be written to
	keys  int
}

// Load reads them from a JSON file.
func Load(path string) (*Services, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := &Services{}
	return s, json.Unmarshal(raw, s)
}

// Cluster serves the objects and logs. Requests for a namespace fail when Broken has "cluster" and its app.
func (s *Services) Cluster() *kubetest.Server {
	k := kubetest.With(s.Objects, s.Logs)
	k.Fail(func(_, path string) int {
		for _, b := range s.Broken {
			if app, ok := strings.CutPrefix(b, "cluster "); ok && strings.Contains(path+"/", "/namespaces/app-"+app+"/") {
				return 500
			}
		}
		return 0
	})
	return k
}

var errRefused = errors.New("refused by the test")

// Calls returns the changes since the last call, as "name app argument".
func (s *Services) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.calls
	s.calls = nil
	return out
}

func (s *Services) fails(call string, app int64) error {
	if slices.Contains(s.Broken, call+" "+strconv.FormatInt(app, 10)) {
		return errRefused
	}
	return nil
}

func (s *Services) change(call string, app int64, args ...any) error {
	s.calls = append(s.calls, strings.TrimSpace(fmt.Sprintln(append([]any{call, app}, args...)...)))
	return s.fails(call, app)
}

func (s *Services) files(app int64) map[string]int64 { return s.Files[strconv.FormatInt(app, 10)] }

// Backups signs links as the real runner does, for a bucket that nobody asks: files that are to go are only noted.
func (s *Services) Backups(cfg *config.Config) backup.Runner {
	return signer{Runner: &backup.Cluster{Config: cfg}, s: s}
}

type signer struct {
	backup.Runner
	s *Services
}

func (r signer) DeleteExports(_ context.Context, keys []string) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for _, key := range keys {
		if slices.Contains(r.s.Broken, "delete_exports "+key) {
			return errRefused
		}
	}
	return r.s.change("delete_exports", 0, strings.Join(keys, " "))
}

// Process writes a picture anew, as the image service did when parity/services.json was made.
func (s *Services) Process(_ context.Context, data []byte, _ string) (*kaisen.Image, error) {
	for _, p := range s.Pictures {
		if !bytes.Equal(p.Input, data) {
			continue
		}
		if p.Code != "" {
			return nil, &kaisen.ImageError{Code: p.Code, Text: p.Text}
		}
		return &kaisen.Image{MIME: p.MIME, Data: p.Data, Width: p.Width, Height: p.Height, Notes: p.Notes}, nil
	}
	return nil, &kaisen.ImageError{Code: "corrupt", Text: "That image couldn't be read. It may be damaged; try exporting it again."}
}

// Notify delivers notifications. A call is "post", 0 and the address, with the signature's header if there is one.
func (s *Services) Notify() notify.Client { return channels{s} }

type channels struct{ s *Services }

func (c channels) Resolve(_ context.Context, host string) (out []netip.Addr, err error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	for _, ip := range c.s.Names[host] {
		out = append(out, netip.MustParseAddr(ip))
	}
	return out, nil
}

func (c channels) Post(_ context.Context, address string, body []byte, headers map[string]string) (int, error) {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	_ = c.s.change("post", 0, address)
	c.s.Posted, c.s.Headers = body, headers
	u, err := url.Parse(address)
	if err != nil {
		return 0, err
	}
	switch status := c.s.Answers[u.Path]; {
	case status == 0:
		return 200, nil
	case status == 1:
		return 0, notify.ErrTimeout
	case status < 100:
		return 0, notify.ErrUnreachable
	default:
		return status, nil
	}
}

// Databases is a server for them, whichever is asked for.
func (s *Services) Databases(on dbadmin.Server) dbadmin.Admin { return databases{s: s, on: on} }

type databases struct {
	dbadmin.Admin // for the calls that no request makes
	s             *Services
	on            dbadmin.Server
}

// Ping is noted as "ping", 0, the host and the password.
func (d databases) Ping(context.Context) error {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	if why := d.s.Refused[d.on.Host]; why != "" {
		return dbadmin.Refusal(why)
	}
	return d.s.change("ping", 0, d.on.Host, d.on.Password)
}

// Health is a busy server's, or that nobody can sign in.
func (d databases) Health(context.Context) (*dbadmin.Health, error) {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	if d.s.Refused[d.on.Host] != "" {
		return nil, &mysql.MySQLError{Number: 1045, Message: "Access denied for user 'root'"}
	}
	return &dbadmin.Health{Connected: 4, Running: 1, MostConnected: 9, MaxConnections: 25, DataBytes: 12 << 20, UptimeSeconds: 3600}, nil
}

func (d databases) SetPassword(_ context.Context, app int64, _ string) error {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return d.s.change("set_password", app)
}

func (d databases) SetConnections(_ context.Context, app, limit int64) error {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return d.s.change("set_user_connection_limit", app, limit)
}

func (d databases) Size(_ context.Context, app int64) (int64, error) {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return d.s.Sizes[strconv.FormatInt(app, 10)], d.s.fails("db_size_bytes", app)
}

func (d databases) Freeze(_ context.Context, app int64, _ string, _ bool) (*dbadmin.Ended, error) {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return &dbadmin.Ended{Listed: 1, Killed: 1}, d.s.change("set_read_only", app, true)
}

func (d databases) Unfreeze(_ context.Context, app int64) error {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	return d.s.change("set_read_only", app, false)
}

// Store is the object store.
func (s *Services) Store() objectstore.Store { return buckets{s: s} }

type buckets struct {
	objectstore.Store
	s *Services
}

func (b buckets) size(app int64) (n int64) {
	for _, size := range b.s.files(app) {
		n += size
	}
	return n
}

func (b buckets) Size(_ context.Context, app int64) (int64, error) {
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	return b.size(app), b.s.fails("bucket_size_bytes", app)
}

func (b buckets) Usage(_ context.Context, app int64) (*objectstore.Usage, error) {
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	u := &objectstore.Usage{Size: b.size(app), Objects: int64(len(b.s.files(app)))}
	for key, size := range b.s.files(app) {
		name, _, folder := strings.Cut(key, "/")
		if name += "/"; !folder {
			name = ""
		}
		i := slices.IndexFunc(u.Top, func(p objectstore.Prefix) bool { return p.Name == name })
		if i < 0 {
			i, u.Top = len(u.Top), append(u.Top, objectstore.Prefix{Name: name})
		}
		u.Top[i].Size, u.Top[i].Objects = u.Top[i].Size+size, u.Top[i].Objects+1
	}
	slices.SortFunc(u.Top, func(a, b objectstore.Prefix) int { return cmp.Compare(b.Size, a.Size) })
	u.Top = u.Top[:min(5, len(u.Top))]
	return u, b.s.fails("usage", app)
}

func (b buckets) DeleteObjects(_ context.Context, app int64, prefix string, limit int) (n int, more bool, err error) {
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	if err := b.s.change("delete_objects", app, prefix); err != nil {
		return 0, false, err
	}
	for key := range b.s.files(app) {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if n == limit {
			return n, true, nil
		}
		delete(b.s.files(app), key)
		n++
	}
	return n, false, nil
}

func (b buckets) Presign(_ context.Context, app int64, _, key string, _ int64, _ time.Duration) (string, error) {
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	return fmt.Sprintf("https://pp-%d.atl1.digitaloceanspaces.com/%s?X-Amz-Signature=fakesig", app, key), b.s.fails("presign", app)
}

func (b buckets) SetReadOnly(ctx context.Context, app int64, on bool) (*objectstore.Creds, error) {
	b.s.mu.Lock()
	err := b.s.change("set_read_only", app, on)
	same := b.s.only[app] == on
	if b.s.only == nil {
		b.s.only = map[int64]bool{}
	}
	if err == nil {
		b.s.only[app] = on
	}
	b.s.mu.Unlock()
	if err != nil || same {
		return nil, err
	}
	return b.Rotate(ctx, app, "")
}

func (b buckets) Rotate(_ context.Context, app int64, _ string) (*objectstore.Creds, error) {
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	b.s.keys++
	return &objectstore.Creds{Endpoint: "https://atl1.digitaloceanspaces.com", Region: "atl1", Bucket: fmt.Sprintf("pp-%d", app),
		KeyID: fmt.Sprintf("key-%d", b.s.keys), Secret: "not-the-password"}, b.s.change("rotate_key", app)
}

func (b buckets) RevokeOthers(_ context.Context, app int64, keep string, _ time.Duration) error {
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	return b.s.change("revoke_other_keys", app, keep)
}

func (b buckets) DeleteKey(_ context.Context, id string) error {
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	return b.s.change("delete_key", 0, id)
}
