package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/netsafe"
)

const config = `{"config":{"User":"10001"}}`

// private is a registry with one image that only l may pull. Its token service and its storage have hosts of their own.
type private struct {
	l      *Login
	scheme string // how it asks for the login
	down   int    // what its token service answers instead, if not 0
	seen   map[string][]string
}

func (p *private) RoundTrip(r *http.Request) (*http.Response, error) {
	auth := r.Header.Get("Authorization")
	p.seen[r.URL.Host] = append(p.seen[r.URL.Host], auth)
	answer := func(status int, body string, header ...string) (*http.Response, error) {
		h := http.Header{}
		for i := 0; i < len(header); i += 2 {
			h.Add(header[i], header[i+1])
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	need := p.l.basic()
	if p.scheme != "basic" {
		need = "Bearer pull"
	}
	switch {
	case r.URL.Host == "storage.example.net":
		return answer(200, config)
	case r.URL.Host == "auth.example.net":
		if p.down != 0 {
			return answer(p.down, "")
		}
		if auth != p.l.basic() || r.URL.Query().Get("scope") != "repository:me/app:pull" {
			return answer(403, "")
		}
		return answer(200, `{"token":"pull"}`)
	case r.URL.Path == "/v2/" && p.scheme == "both":
		return answer(401, "", "Www-Authenticate", `Basic realm="x"`, "Www-Authenticate", `Bearer realm="https://auth.example.net/t",service="s"`)
	case r.URL.Path == "/v2/" && p.scheme == "basic":
		return answer(401, "", "Www-Authenticate", `basic realm="x"`)
	case r.URL.Path == "/v2/":
		return answer(401, "", "Www-Authenticate", `Bearer realm="https://auth.example.net/t",service="s"`)
	case auth != need:
		return answer(401, "")
	case strings.Contains(r.URL.Path, "/blobs/"):
		return answer(307, "", "Location", "https://storage.example.net/blob")
	}
	return answer(200, fmt.Sprintf(`{"config":{"digest":%q},"layers":[{"size":5}]}`, digestOf([]byte(config))), "Content-Type", "application/vnd.oci.image.manifest.v1+json")
}

func TestPrivateImages(t *testing.T) {
	me := &Login{"me", "not-the-password"}
	for _, scheme := range []string{"bearer", "basic", "both"} {
		for name, x := range map[string]struct {
			l    *Login
			down int
			want error // nil = it can be read
		}{"right": {me, 0, nil}, "wrong": {&Login{"me", "other"}, 0, ErrNoImage}, "none": {nil, 0, ErrNoImage}, "down": {me, 503, errors.New("")}, "busy": {me, 429, errors.New("")}} {
			if x.down != 0 && scheme == "basic" {
				continue
			}
			p := &private{me, scheme, x.down, map[string][]string{}}
			c := NewClient(&netsafe.Dialer{})
			c.http.Transport = p
			i, err := c.Inspect(t.Context(), "reg.example.com/me/app:1", x.l)
			d, err2 := c.Digest(t.Context(), "reg.example.com/me/app:1", x.l)
			if (err == nil) != (x.want == nil) || (err2 == nil) != (x.want == nil) || errors.Is(err, ErrNoImage) != (x.want == ErrNoImage) || errors.Is(err2, ErrNoImage) != (x.want == ErrNoImage) {
				t.Errorf("%s, %s: %v, %v", scheme, name, err, err2)
			}
			if x.want == nil && (i.Size != 5 || i.User != "10001" || i.Digest != d || d == "") {
				t.Errorf("%s, %s: %+v %s", scheme, name, i, d)
			}
			for _, e := range []error{err, err2} {
				if e != nil && x.l != nil && strings.Contains(e.Error(), x.l.Token) {
					t.Errorf("the error tells the token: %v", e)
				}
			}
			for host, all := range p.seen {
				for _, a := range all {
					if host == "storage.example.net" && a != "" || host == "reg.example.com" && scheme != "basic" && strings.HasPrefix(a, "Basic") {
						t.Errorf("%s, %s: %s got %q", scheme, name, host, a)
					}
				}
			}
		}
	}
}

func TestHost(t *testing.T) {
	for ref, want := range map[string]string{"nginx": Hub, "me/app:1": Hub, "docker.io/me/app": Hub, "index.docker.io/me/app": Hub, "ghcr.io/me/app@sha256:" + strings.Repeat("a", 64): "ghcr.io",
		"GHCR.io/me/app": "ghcr.io", "reg.example.com:5000/app": "reg.example.com:5000", "https://ghcr.io/me/app": "", "": ""} {
		if got := Host(ref); got != want {
			t.Errorf("%q: %q, want %q", ref, got, want)
		}
	}
}

func TestPullConfig(t *testing.T) {
	for host, names := range map[string]int{"ghcr.io": 1, Hub: 3} {
		doc, err := PullConfig(host, &Login{"me", "not \"the\" password"})
		var got struct {
			Auths map[string]struct{ Username, Password, Auth string }
		}
		if err == nil {
			err = json.Unmarshal([]byte(doc), &got)
		}
		if err != nil || len(got.Auths) != names {
			t.Fatal(doc, err)
		}
		for name, a := range got.Auths {
			if a.Username != "me" || a.Password != "not \"the\" password" || a.Auth != "bWU6bm90ICJ0aGUiIHBhc3N3b3Jk" {
				t.Errorf("%s: %+v", name, a)
			}
		}
		if _, ok := got.Auths["https://index.docker.io/v1/"]; ok != (host == Hub) {
			t.Error(doc)
		}
	}
}
