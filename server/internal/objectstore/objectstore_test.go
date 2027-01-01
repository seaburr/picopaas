package objectstore

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/s3"
)

var ctx = context.Background()

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// app uses a bucket with the key the store gave it.
type app struct{ *Creds }

func (a app) do(method, key, body string) (string, error) {
	c := s3.Client{Endpoint: a.Endpoint, Region: a.Region, KeyID: a.KeyID, Secret: a.Secret, PathStyle: true}
	u, err := c.Presign(method, a.Bucket, key, int64(len(body)), time.Minute)
	if err != nil {
		return "", err
	}
	return fetch(method, u, body)
}

func (a app) put(key, body string) error { _, err := a.do("PUT", key, body); return err }

func fetch(method, u, body string) (string, error) {
	r, err := http.NewRequest(method, u, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%d %s", resp.StatusCode, b)
	}
	return string(b), err
}

// Both stores keep the same promises. Garage is a real one, from scripts/dev/garage-up.sh; server/test.sh starts it.
func TestContract(t *testing.T) {
	stores := map[string]Store{"spaces": newFake(t).store()}
	if u := os.Getenv("GARAGE_TEST_ADMIN_URL"); u != "" {
		stores["garage"] = NewGarage(u+"/", os.Getenv("GARAGE_TEST_ADMIN_TOKEN"), os.Getenv("GARAGE_TEST_S3_ENDPOINT")+"/", os.Getenv("GARAGE_TEST_REGION"),
			os.Getenv("GARAGE_TEST_ACCESS_KEY_ID"), os.Getenv("GARAGE_TEST_SECRET_ACCESS_KEY"))
	}
	for name, s := range stores {
		t.Run(name, func(t *testing.T) { t.Parallel(); contract(t, s) })
	}
}

func contract(t *testing.T, s Store) {
	id := 1_000_000 + rand.Int64N(1_000_000_000)
	first := func(id int64) app {
		c, err := s.Create(ctx, id)
		must(t, err)
		t.Cleanup(func() { must(t, s.Delete(ctx, id)) })
		return app{c}
	}
	a, b := first(id), first(id+1)
	if !strings.HasPrefix(a.Bucket, fmt.Sprintf("pp-%d-", id)) || a.Secret == "" || a.Endpoint == "" || a.Region == "" {
		t.Fatalf("credentials %+v", a.Creds)
	}
	objects := map[string]string{"img/a b+c.png": strings.Repeat("a", 100), "img/\u00e9%2F.png": strings.Repeat("b", 50), "doc/c.txt": strings.Repeat("c", 10), "root.txt": "12345"}
	for k, v := range objects {
		must(t, a.put(k, v))
		if got, err := a.do("GET", k, ""); err != nil || got != v {
			t.Errorf("%q came back as %q, %v", k, got, err)
		}
	}
	if err := (app{&Creds{a.Endpoint, a.Region, b.Bucket, a.KeyID, a.Secret}}).put("x", "x"); err == nil {
		t.Error("an app wrote into another's bucket")
	}

	u, err := s.Usage(ctx, id)
	want := &Usage{165, 4, []Prefix{{"img/", 150, 2}, {"doc/", 10, 1}, {"", 5, 1}}}
	if err != nil || !reflect.DeepEqual(u, want) {
		t.Errorf("usage %+v, %v", u, err)
	}
	var size int64
	for range 40 { // Garage counts a moment later
		if size, err = s.Size(ctx, id); size == 165 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || size != 165 {
		t.Errorf("size %d, %v", size, err)
	}

	up, err := s.Presign(ctx, id, "PUT", "up/f", 5, time.Minute)
	must(t, err)
	if _, err := fetch("PUT", up, "too long"); err == nil {
		t.Error("uploaded more than was signed")
	}
	if _, err := fetch("PUT", up, "12345"); err != nil {
		t.Error(err)
	}
	down, err := s.Presign(ctx, id, "GET", "up/f", 0, time.Minute)
	must(t, err)
	if got, err := fetch("GET", down, ""); err != nil || got != "12345" {
		t.Errorf("downloaded %q, %v", got, err)
	}

	// Read-only and back. Whoever stores the new key revokes the others.
	freeze := func(on bool) {
		t.Helper()
		c, err := s.SetReadOnly(ctx, id, on)
		must(t, err)
		if c != nil {
			must(t, s.RevokeOthers(ctx, id, c.KeyID, 0))
			a = app{c}
		}
	}
	for range 2 {
		freeze(true)
		if a.put("no", "x") == nil {
			t.Error("a read-only app wrote")
		}
	}
	if _, err := a.do("GET", "root.txt", ""); err != nil {
		t.Errorf("a read-only app can't read: %v", err)
	}
	c, err := s.Rotate(ctx, id, a.KeyID)
	must(t, err)
	if (app{c}).put("no", "x") == nil {
		t.Error("rotating the key let a read-only app write")
	}
	must(t, s.DeleteKey(ctx, c.KeyID))
	freeze(false)
	must(t, a.put("yes", "x"))

	old := a
	c, err = s.Rotate(ctx, id, a.KeyID)
	must(t, err)
	must(t, old.put("yes", "y")) // until the app has the new one
	must(t, s.RevokeOthers(ctx, id, c.KeyID, 0))
	if old.put("yes", "z") == nil {
		t.Error("a revoked key still works")
	}
	must(t, app{c}.put("yes", "z"))

	for _, d := range []struct {
		prefix string
		limit  int
		want   int
		more   bool
	}{{"img/", 100, 2, false}, {"", 2, 2, true}, {"", 2, 2, false}, {"", 2, 0, false}} { // doc/c.txt, root.txt, up/f, yes
		if n, more, err := s.DeleteObjects(ctx, id, d.prefix, d.limit); n != d.want || more != d.more || err != nil {
			t.Errorf("deleting %+v: %d, %v, %v", d, n, more, err)
		}
	}
	must(t, app{c}.put("last", "x"))
	for range 2 { // the second time it's gone already
		must(t, s.Delete(ctx, id))
	}
	if _, err := (app{c}).do("GET", "last", ""); err == nil {
		t.Error("read from a deleted bucket")
	}
	u, err = s.Usage(ctx, id)
	size, err2 := s.Size(ctx, id)
	n, more, err3 := s.DeleteObjects(ctx, id, "", 5)
	if err := errors.Join(err, err2, err3); err != nil || u.Objects != 0 || size != 0 || n != 0 || more {
		t.Errorf("without a bucket: %+v, %d, %d, %v, %v", u, size, n, more, err)
	}
	_, err = s.Presign(ctx, id, "GET", "x", 0, time.Minute)
	_, err2 = s.SetReadOnly(ctx, id, true)
	_, err3 = s.Rotate(ctx, id, "")
	if err == nil || err2 == nil || err3 == nil {
		t.Errorf("without a bucket: %v, %v, %v", err, err2, err3)
	}
	must(t, b.put("still", "here"))
}

// --- a store in memory: DigitalOcean's API for keys, Garage's administration, and as much S3 as the platform uses ---

type fake struct {
	mu      sync.Mutex
	url     string
	buckets map[string]map[string][]byte
	keys    []spacesKey
	n       int
	page    int                         // objects in one listing
	fail    func(method, at string) int // the status to refuse with
	stuck   string                      // an object that can't be deleted
	calls   []string
}

func newFake(t *testing.T) *fake {
	f := &fake{buckets: map[string]map[string][]byte{}, page: 2}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fake) store() *Spaces {
	s := NewSpaces("atl1", "token", "platform", "not-the-password")
	s.api.base, s.s3.Endpoint, s.s3.PathStyle = f.url, f.url, true
	return s
}

func (f *fake) garage() *Garage {
	return NewGarage(f.url, "token", f.url, "garage", "platform", "not-the-password")
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	path, q := r.URL.Path, r.URL.Query()
	f.calls = append(f.calls, r.Method+" "+path)
	if f.fail != nil {
		if status := f.fail(r.Method, path); status != 0 {
			w.WriteHeader(status)
			return
		}
	}
	if strings.HasPrefix(path, "/v2/") {
		if r.Header.Get("Authorization") != "Bearer token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(path, "/v2/spaces/keys") {
			f.digitalOcean(w, r, body)
			return
		}
		f.administration(w, strings.TrimPrefix(path, "/v2/"), q.Get("id"), body)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	objects, there := f.buckets[bucket]
	if cred := q.Get("X-Amz-Credential"); cred != "" { // an app, or a URL the platform signed
		id, _, _ := strings.Cut(cred, "/")
		can := id == "platform"
		for _, k := range f.keys {
			can = can || k.ID == id && k.Grants[0].Bucket == bucket && (r.Method == "GET" || k.Grants[0].Permission == "readwrite")
		}
		if signed := q.Get("X-Amz-SignedHeaders"); !can || !there || r.Method == "PUT" && signed != "content-length;host" || r.Method == "PUT" && id == "platform" && len(body) != 5 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method == "PUT" {
			objects[key] = body
		} else if v, ok := objects[key]; ok {
			_, _ = w.Write(v)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=platform/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch {
	case bucket == "":
		_, _ = io.WriteString(w, "<L><Buckets>")
		for _, n := range slices.Sorted(maps.Keys(f.buckets)) {
			fmt.Fprintf(w, "<Bucket><Name>%s</Name></Bucket>", n)
		}
		_, _ = io.WriteString(w, "</Buckets></L>")
	case r.Method == "PUT":
		f.buckets[bucket] = map[string][]byte{}
	case !there:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == "DELETE":
		if len(objects) > 0 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		delete(f.buckets, bucket)
	case r.Method == "POST":
		var in struct{ Object []s3.Object }
		if xml.Unmarshal(body, &in) != nil || r.Header.Get("x-amz-checksum-crc32") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, "<R>")
		for _, o := range in.Object {
			if o.Key == f.stuck {
				_, _ = io.WriteString(w, "<Error><Key>x</Key></Error>")
				continue
			}
			delete(objects, o.Key)
		}
		_, _ = io.WriteString(w, "</R>")
	default:
		var keys []string
		for _, k := range slices.Sorted(maps.Keys(objects)) {
			if strings.HasPrefix(k, q.Get("prefix")) && k > q.Get("continuation-token") {
				keys = append(keys, k)
			}
		}
		_, _ = io.WriteString(w, "<L>")
		if len(keys) > f.page {
			keys = keys[:f.page]
			_, _ = io.WriteString(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>")
			_ = xml.EscapeText(w, []byte(keys[f.page-1]))
			_, _ = io.WriteString(w, "</NextContinuationToken>")
		}
		for _, k := range keys {
			_, _ = io.WriteString(w, "<Contents><Key>")
			_ = xml.EscapeText(w, []byte(k))
			fmt.Fprintf(w, "</Key><Size>%d</Size></Contents>", len(objects[k]))
		}
		_, _ = io.WriteString(w, "</L>")
	}
}

func (f *fake) newKey(name string) spacesKey {
	f.n++
	return spacesKey{Name: name, ID: fmt.Sprintf("key%d", f.n), Secret: "not-the-password"}
}

func (f *fake) digitalOcean(w http.ResponseWriter, r *http.Request, body []byte) {
	switch r.Method {
	case "GET":
		n, _ := strconv.Atoi(r.URL.Query().Get("page"))
		from := min((n-1)*200, len(f.keys))
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": f.keys[from:min(from+200, len(f.keys))]})
	case "POST":
		var in spacesKey
		_ = json.Unmarshal(body, &in)
		k := f.newKey(in.Name)
		k.Grants = in.Grants
		f.keys = append(f.keys, k)
		_ = json.NewEncoder(w).Encode(map[string]any{"key": k})
	case "DELETE":
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		f.keys = slices.DeleteFunc(f.keys, func(k spacesKey) bool { return k.ID == id })
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fake) administration(w http.ResponseWriter, action, id string, body []byte) {
	var in struct {
		GlobalAlias, Name, BucketID, AccessKeyID string
		Permissions                              rights
	}
	_ = json.NewDecoder(bytes.NewReader(body)).Decode(&in)
	var out any
	switch action {
	case "ListBuckets":
		l := []any{}
		for _, n := range slices.Sorted(maps.Keys(f.buckets)) {
			l = append(l, map[string]any{"id": "id-" + n, "globalAliases": []string{n}})
		}
		out = l
	case "CreateBucket":
		f.buckets[in.GlobalAlias] = map[string][]byte{}
		out = map[string]any{"id": "id-" + in.GlobalAlias}
	case "DeleteBucket":
		delete(f.buckets, strings.TrimPrefix(id, "id-"))
	case "GetBucketInfo":
		n := 0
		for _, v := range f.buckets[strings.TrimPrefix(id, "id-")] {
			n += len(v)
		}
		out = map[string]any{"bytes": n}
	case "ListKeys":
		l := []any{}
		for _, k := range f.keys {
			l = append(l, map[string]any{"id": k.ID, "name": k.Name})
		}
		out = l
	case "CreateKey":
		k := f.newKey(in.Name)
		k.Grants = []grant{{}}
		f.keys = append(f.keys, k)
		out = map[string]any{"accessKeyId": k.ID, "secretAccessKey": k.Secret}
	case "DeleteKey":
		f.keys = slices.DeleteFunc(f.keys, func(k spacesKey) bool { return k.ID == id })
	case "GetKeyInfo":
		for _, k := range f.keys {
			if k.ID == id {
				out = map[string]any{"buckets": []any{map[string]any{"id": "id-other", "permissions": rights{Write: true}},
					map[string]any{"id": "id-" + k.Grants[0].Bucket, "permissions": rights{Read: true, Write: k.Grants[0].Permission == "readwrite"}}}}
			}
		}
	case "AllowBucketKey", "DenyBucketKey":
		for i := range f.keys {
			if k := &f.keys[i]; k.ID == in.AccessKeyID {
				k.Grants[0].Bucket = strings.TrimPrefix(in.BucketID, "id-")
				if in.Permissions.Write {
					k.Grants[0].Permission = map[string]string{"AllowBucketKey": "readwrite", "DenyBucketKey": "read"}[action]
				}
			}
		}
	}
	if out != nil {
		_ = json.NewEncoder(w).Encode(out)
	}
}

func TestGarageInMemory(t *testing.T) { contract(t, newFake(t).garage()) }

// What was made before a step failed is removed again.
func TestCreateCleansUp(t *testing.T) {
	for name, at := range map[string]string{"spaces": "POST /v2/spaces/keys", "garage key": "POST /v2/CreateKey", "garage rights": "POST /v2/AllowBucketKey", "garage platform": "platform"} {
		f := newFake(t)
		grants := 0
		f.fail = func(method, path string) int {
			if path == "/v2/AllowBucketKey" {
				grants++
			}
			if method+" "+path == at || at == "platform" && grants == 2 && path == "/v2/AllowBucketKey" {
				return 500
			}
			return 0
		}
		s := Store(f.garage())
		if name == "spaces" {
			s = f.store()
		}
		if _, err := s.Create(ctx, 7); err == nil || !strings.Contains(err.Error(), "500") {
			t.Errorf("%s: error %v", name, err)
		}
		if len(f.buckets)+len(f.keys) > 0 {
			t.Errorf("%s: left %v and %v", name, f.buckets, f.keys)
		}
	}
}

// When a step of anything fails, the caller hears of it.
func TestFailures(t *testing.T) {
	for name, make := range map[string]func(*fake) Store{"spaces": func(f *fake) Store { return f.store() }, "garage": func(f *fake) Store { return f.garage() }} {
		for what, run := range map[string]func(Store) error{
			"create": func(s Store) error { _, err := s.Create(ctx, 8); return err }, "delete": func(s Store) error { return s.Delete(ctx, 7) },
			"size": func(s Store) error { _, err := s.Size(ctx, 7); return err }, "usage": func(s Store) error { _, err := s.Usage(ctx, 7); return err },
			"delete objects": func(s Store) error { _, _, err := s.DeleteObjects(ctx, 7, "", 9); return err },
			"presign":        func(s Store) error { _, err := s.Presign(ctx, 7, "GET", "x", 0, time.Minute); return err },
			"read-only":      func(s Store) error { _, err := s.SetReadOnly(ctx, 7, true); return err }, "rotate": func(s Store) error { _, err := s.Rotate(ctx, 7, ""); return err },
			"revoke": func(s Store) error { return s.RevokeOthers(ctx, 7, "", 0) },
		} {
			for step := 1; ; step++ { // fail the first request, then the second, and so on
				f := newFake(t)
				s := make(f)
				c, err := s.Create(ctx, 7)
				must(t, err)
				must(t, (app{c}).put("x", "12345"))
				n := 0
				f.fail = func(string, string) int {
					if n++; n == step {
						return http.StatusInternalServerError
					}
					return 0
				}
				err = run(s)
				if n < step {
					must(t, err)
					break
				}
				if err == nil || strings.Contains(err.Error(), "not-the-password") {
					t.Errorf("%s, %s, request %d failed: error %v", name, what, step, err)
				}
			}
		}
		f := newFake(t)
		s := make(f)
		c, err := s.Create(ctx, 7)
		must(t, err)
		for _, k := range []string{"a", "b", "c"} {
			must(t, (app{c}).put(k, "12345"))
		}
		f.stuck = "b"
		if n, _, err := s.DeleteObjects(ctx, 7, "", 9); n != 1 || err == nil {
			t.Errorf("%s: deleted %d, %v", name, n, err)
		}
		if err := s.Delete(ctx, 7); err == nil || f.buckets[c.Bucket] == nil {
			t.Errorf("%s: deleted a bucket that isn't empty: %v", name, err)
		}
	}
}

func TestNoKeyInAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "{}") }))
	defer srv.Close()
	f := &fake{url: srv.URL}
	if _, err := f.store().newKey(ctx, "x", "b", "read"); !errors.Is(err, errKey) {
		t.Errorf("spaces: %v", err)
	}
	if _, err := f.garage().newKey(ctx, "x", "id", "b", true); !errors.Is(err, errKey) {
		t.Errorf("garage: %v", err)
	}
	if err := (&api{base: srv.URL, http: srv.Client()}).call(ctx, "GET", "", nil, nil, &[]int{}); err == nil {
		t.Error("took an object for a list")
	}
}

// More keys than one page has, and an account that has other platforms' keys in it.
func TestManyKeys(t *testing.T) {
	f := newFake(t)
	for i := range 450 {
		f.keys = append(f.keys, spacesKey{Name: fmt.Sprintf("pp-%d", 1000+i), ID: fmt.Sprint("k", i), Grants: []grant{{"b", "read"}}})
	}
	f.keys = append(f.keys, spacesKey{Name: "pp-1-abc", ID: "mine", Grants: []grant{{"b", "read"}}}, spacesKey{Name: "pp-10", ID: "other"}, spacesKey{Name: "xpp-1", ID: "foreign"})
	keys, err := f.store().keys(ctx, 1)
	if err != nil || len(keys) != 1 || keys[0].ID != "mine" {
		t.Errorf("keys %v, %v", keys, err)
	}
}

func TestUsageScansSoMuch(t *testing.T) {
	f := newFake(t)
	f.page = 1000
	b := map[string][]byte{}
	for i := range scanMax + 10 {
		b[fmt.Sprintf("%05d/x", i)] = nil
	}
	f.buckets["pp-1-abcdef"] = b
	if u, err := f.store().Usage(ctx, 1); err != nil || u.Objects != scanMax || len(u.Top) != topMax {
		t.Errorf("usage %+v, %v", u, err)
	}
}

// While an older key waits to be revoked, the current one decides what a new one may do: an app over its limit must not get the
// right to write from a rotation.
func TestRotateWithTwoKeys(t *testing.T) {
	for _, x := range []struct {
		current string
		rights  []string
		want    string
	}{
		{"k1", []string{"readwrite", "read"}, "read"}, {"k1", []string{"read", "readwrite"}, "readwrite"}, {"k0", []string{"readwrite", "read"}, "readwrite"},
		{"gone", []string{"readwrite", "read"}, "read"}, {"gone", []string{"readwrite", "readwrite"}, "readwrite"}, {"gone", []string{""}, "read"},
	} {
		f := newFake(t)
		for i, r := range x.rights {
			f.keys = append(f.keys, spacesKey{Name: "pp-7", ID: fmt.Sprint("k", i), Grants: []grant{{"b", r}}})
		}
		_, err := f.store().Rotate(ctx, 7, x.current)
		must(t, err)
		if got := f.keys[len(f.keys)-1].Grants[0]; got != (grant{"b", x.want}) {
			t.Errorf("%+v: got %v", x, got)
		}
	}
}

func TestRevokeWaits(t *testing.T) {
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	for _, x := range []struct {
		made string
		wait time.Duration
		left int
	}{{ago(time.Minute), 5 * time.Minute, 2}, {ago(6 * time.Minute), 5 * time.Minute, 1}, {ago(time.Minute), 0, 1}, {"", 5 * time.Minute, 1}, {"soon", 5 * time.Minute, 1}} {
		f := newFake(t)
		f.keys = []spacesKey{{Name: "pp-7", ID: "old", Grants: []grant{{"b", "readwrite"}}}, {Name: "pp-7-x", ID: "new", Grants: []grant{{"b", "read"}}, Made: x.made}}
		must(t, f.store().RevokeOthers(ctx, 7, "new", x.wait))
		if len(f.keys) != x.left || f.keys[len(f.keys)-1].ID != "new" {
			t.Errorf("%+v: left %v", x, f.keys)
		}
	}
}
