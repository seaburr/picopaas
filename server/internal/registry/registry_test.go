package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/netsafe"
)

// talk is a recorded conversation: gen_golden.py played it to Python's client.
type talk struct {
	Name, Ref string
	Answers   map[string][3]json.RawMessage // by URL: status, headers, body
	Needs     string                        // the Authorization header that the registry wants
	Open      []string                      // addresses that must not get it
	Want      *Info
	Digest    string // what the short lookup finds, "" = an error
}

func (k *talk) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: 404, Header: http.Header{}, Body: http.NoBody, Request: r}
	a, ok := k.Answers[r.URL.String()]
	guarded := k.Needs != "" && r.URL.Host == "reg.example.com" && r.URL.Path != "/v2/"
	for _, open := range k.Open {
		guarded = guarded && r.URL.String() != open
	}
	auth := r.Header.Get("Authorization")
	if !ok || guarded && auth != k.Needs || !guarded && auth != "" {
		return resp, nil
	}
	var header map[string]string
	var body string
	if err := errors.Join(json.Unmarshal(a[0], &resp.StatusCode), json.Unmarshal(a[1], &header), json.Unmarshal(a[2], &body)); err != nil {
		return nil, err
	}
	for name, v := range header {
		resp.Header.Set(name, v)
	}
	if strings.HasPrefix(body, "PAD ") {
		body = strings.Repeat(" ", 5<<20)
	}
	resp.Body = io.NopCloser(strings.NewReader(body))
	return resp, nil
}

func (k *talk) client() *Client {
	c := NewClient(&netsafe.Dialer{})
	c.http.Transport = k
	return c
}

func talks(t testing.TB) (out []*talk) {
	raw, err := os.ReadFile("../../testdata/registries.json")
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil || len(out) < 100 {
		t.Fatal(len(out), err)
	}
	return out
}

func TestInspectMatchesPython(t *testing.T) {
	for _, k := range talks(t) {
		got, err := k.client().Inspect(context.Background(), k.Ref, nil)
		switch {
		case k.Want == nil && err == nil:
			t.Errorf("%s: %+v, want an error", k.Name, got)
		case k.Want != nil && (err != nil || got != *k.Want):
			t.Errorf("%s: %+v, %v, want %+v", k.Name, got, err, *k.Want)
		}
	}
}

func TestDigestMatchesPython(t *testing.T) {
	found := 0
	for _, k := range talks(t) {
		got, err := k.client().Digest(context.Background(), k.Ref, nil)
		if got != k.Digest || (err != nil) != (k.Digest == "") {
			t.Errorf("%s: %q, %v, want %q", k.Name, got, err, k.Digest)
		}
		if got != "" {
			found++
		}
	}
	if found < 20 {
		t.Error("only", found, "conversations end with a digest")
	}
}

func TestPin(t *testing.T) {
	for _, x := range [][4]string{{"me/app:v1", "sha256:a", "me/app@sha256:a", "v1"}, {"me/app", "sha256:a", "me/app@sha256:a", "latest"}, {"me/app:v1", "", "me/app:v1", "v1"},
		{"host:5000/app", "sha256:a", "host:5000/app@sha256:a", "latest"}, {"me/app@sha256:a", "sha256:a", "me/app@sha256:a", ""}, {"me/app@sha256:a", "sha256:b", "me/app@sha256:b", ""}} {
		if got := Pin(x[0], x[1]); got != x[2] {
			t.Errorf("%s at %q: %s, want %s", x[0], x[1], got, x[2])
		}
		if got := Tag(x[0]); got != x[3] {
			t.Errorf("the tag of %s: %q, want %q", x[0], got, x[3])
		}
	}
}

func TestReferences(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	for ref, want := range map[string]string{
		"nginx": "registry-1.docker.io library/nginx latest", "nginx:1.25": "registry-1.docker.io library/nginx 1.25", "me/app": "registry-1.docker.io me/app latest",
		"ghcr.io/me/app:1.2": "ghcr.io me/app 1.2", "localhost:5000/app:dev": "localhost:5000 app dev", "localhost/app": "localhost app latest", "ghcr.io/me/app@" + d: "ghcr.io me/app " + d,
		"ghcr.io/me/app:tag@" + d: "", "me/App": "", "a@b@c": "", "ghcr.io:x/a": "", "-a.b/c": "", "https://ghcr.io/a": "", "a//b": "", "a/b:" + strings.Repeat("x", 129): "", "user:pw@ghcr.io/a": "",
		"ghcr.io/me/app@sha512:" + strings.Repeat("a", 128): "",
	} {
		host, repo, version, err := parse(ref)
		if got := strings.TrimSpace(host + " " + repo + " " + version); got != want || (err != nil) != (want == "") {
			t.Errorf("%q: %q, %v", ref, got, err)
		}
	}
}

// No redirect, realm or manifest may send the client to the platform's own network.
func TestPrivateAddressesAreRefused(t *testing.T) {
	c := NewClient(&netsafe.Dialer{})
	for _, ref := range []string{"127.0.0.1/a", "localhost/a", "169.254.169.254/a", "10.0.0.1:5000/a"} {
		if _, err := c.Inspect(context.Background(), ref, nil); !errors.Is(err, netsafe.ErrNotPublic) {
			t.Errorf("%s: %v", ref, err)
		}
	}
	for _, k := range talks(t) {
		if k.Name != "redirect" && k.Name != "token" {
			continue
		}
		var asked []string
		c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if asked = append(asked, r.URL.Host); r.URL.Host != "reg.example.com" {
				return nil, netsafe.ErrNotPublic // what the dialer says when that name leads inside
			}
			return k.RoundTrip(r)
		})
		if _, err := c.Inspect(context.Background(), k.Ref, nil); !errors.Is(err, netsafe.ErrNotPublic) {
			t.Errorf("%s: %v after %v", k.Name, err, asked)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheck(t *testing.T) {
	const mib = 1 << 20
	for user, want := range map[string]int64{"10001": 0, "1:0": 0, " 5 ": 0, "app": 10001, "app:0": 10001, "1a": 10001, "٣": 10001, "": -1, "0": -1, "00": -1, "root": -1, " root :x": -1, "0:5": -1, ":5": -1} {
		uid, err := Check(Info{Size: 1, User: user}, 10)
		if (err != nil) != (want < 0) || uid.Valid != (want > 0) || want > 0 && uid.Int64 != want {
			t.Errorf("%q: %v, %v", user, uid, err)
		}
	}
	if _, err := Check(Info{Size: 10 * mib, User: "1"}, 10*mib); err != nil {
		t.Error(err)
	}
	_, err := Check(Info{Size: 10*mib + 1, User: "1"}, 10*mib)
	if want := "Image is 11 MB; the limit is 10 MB. Slim it down (for example a -slim or alpine base, or a multi-stage build)."; err == nil || err.Error() != want {
		t.Error(err)
	}
}

// FuzzManifest feeds made-up documents to the client: it must never accept one whose fields can be read in two ways.
func FuzzManifest(f *testing.F) {
	const config = `{"config":{"User":"10001"}}`
	f.Add([]byte(`{"config":{"digest":"CFG"},"layers":[{"size":5}]}`), []byte(config))
	f.Add([]byte(`{"manifests":[{"digest":"CFG","platform":{"os":"linux","architecture":"amd64"}}]}`), []byte(`{"config":{"User":5}}`))
	for _, k := range talks(f) {
		for _, a := range k.Answers {
			var body string
			if json.Unmarshal(a[2], &body) == nil && len(body) < 1000 {
				f.Add([]byte(body), []byte(config))
			}
		}
	}
	f.Fuzz(func(t *testing.T, manifest, config []byte) {
		manifest = bytes.ReplaceAll(manifest, []byte("CFG"), []byte(digestOf(config)))
		c := NewClient(&netsafe.Dialer{})
		c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			body := manifest
			if strings.Contains(r.URL.Path, "/blobs/") {
				body = config
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
		})
		info, err := c.Inspect(context.Background(), "reg.example.com/a/b:1", nil)
		if err != nil {
			return
		}
		var doc struct{ Layers []struct{ Size int64 } } // encoding/json reads it the way the node does
		if err := json.Unmarshal(manifest, &doc); err != nil {
			t.Fatalf("accepted %q: %v", manifest, err)
		}
		var sum int64
		for _, l := range doc.Layers {
			sum += l.Size
		}
		if sum != info.Size && info.Size != 1<<63-1 || info.Digest != digestOf(manifest) {
			t.Fatalf("%q: %+v, the node reads %d", manifest, info, sum)
		}
	})
}
