package kaisen

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type goldenUploads struct {
	Sniffed, Long, Names, Paths, Fits, Answers, Valid [][]json.RawMessage
}

func readUploads(t testing.TB) (g goldenUploads) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/kaisen_uploads.json")
	if err != nil {
		t.Fatal(err)
	}
	load(t, raw, &g)
	return g
}

type seen struct {
	Status        int
	Error, Reason string
}

func refusalOf(t testing.TB, err error) seen {
	t.Helper()
	var no *Refused
	if err != nil && !errors.As(err, &no) {
		t.Fatal(err)
	}
	if no == nil {
		return seen{}
	}
	return seen{no.Status, no.Text, no.Reason}
}

func unbase(t testing.TB, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestUploadRulesMatchPython(t *testing.T) {
	g := readUploads(t)
	kinds := map[string]int{}
	for _, c := range g.Sniffed {
		var data, kind, filename string
		var want struct {
			OK []string
			seen
		}
		var text struct {
			OK bool
			seen
		}
		scan(t, c, &data, &kind, &filename, &want, &text)
		b := unbase(t, data)
		family, ext, err := Sniff(b, kind, filename)
		if no := refusalOf(t, err); no != want.seen || err == nil && !slices.Equal([]string{family, ext}, want.OK) {
			t.Errorf("%.60q as %s named %q: %s %s %+v, want %+v", b, kind, filename, family, ext, no, want)
		}
		kinds[family+" "+ext]++
		if _, err := PlainText(b); refusalOf(t, err) != text.seen {
			t.Errorf("%.60q as text: %v, want %+v", b, err, text)
		}
	}
	if len(kinds) < 7 {
		t.Errorf("only these were tried: %v", kinds)
	}
	for _, c := range g.Long {
		var n int
		var want string
		scan(t, c, &n, &want)
		if _, err := PlainText(make([]byte, n)); n > maxReference && message(err) != want {
			t.Errorf("a text of %d bytes: %v, want %q", n, err, want)
		}
	}
	for _, c := range g.Names {
		var in, description, original, name string
		scan(t, c, &in, &description, &original, &name)
		if got := CleanDescription(in); got != description {
			t.Errorf("description %q: %q, want %q", in, got, description)
		}
		if got := CleanName(in); got != original {
			t.Errorf("name %q: %q, want %q", in, got, original)
		}
		if got := stem(in, "other"); got != name {
			t.Errorf("stored name of %q: %q, want %q", in, got, name)
		}
	}
	for _, c := range g.Paths {
		var taken []string
		var kind, name, ext, want string
		scan(t, c, &taken, &kind, &name, &ext, &want)
		var all []*Asset
		for _, p := range taken {
			all = append(all, &Asset{Path: p})
		}
		if got := freePath(all, kind, name, ext); got != want {
			t.Errorf("%q besides %q: %s, want %s", name, taken, got, want)
		}
	}
}

func TestUploadLimitsMatchPython(t *testing.T) {
	refused := map[string]bool{}
	for _, c := range readUploads(t).Fits {
		var used [5]int64
		var platform, size int64
		var kind, want string
		var old []*int64
		scan(t, c, &used, &platform, &kind, &size, &old, &want)
		var instead *Asset
		if old != nil {
			instead = &Asset{Size: *old[0]}
			if old[1] != nil {
				instead.CreatedBy = sql.NullInt64{Int64: *old[1], Valid: true}
			}
		}
		u := Quota{Files: used[0], Images: used[1], References: used[2], Project: used[3], User: used[4]}
		err := u.allow(platform, kind, size, 7, instead)
		if message(err) != want {
			t.Errorf("%s: %v, want %q", c, err, want)
		}
		if err != nil {
			refused[err.Error()[:18]] = true
		}
	}
	if len(refused) < 6 {
		t.Errorf("only these limits were tried: %v", refused)
	}
}

func plainJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestImageServiceMatchesPython(t *testing.T) {
	g := readUploads(t)
	for _, c := range g.Answers {
		var status int
		var head map[string]string
		var body string
		var want struct {
			Image      json.RawMessage
			Code, Text string
		}
		scan(t, c, &status, &head, &body, &want)
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.String() != "/process?hint=raster" || r.Header.Get("Content-Type") != "application/octet-stream" {
				t.Errorf("%s %s %v", r.Method, r.URL, r.Header)
			}
			for k, v := range head {
				w.Header().Set(k, v)
			}
			w.WriteHeader(status)
			if status != 204 {
				_, _ = w.Write([]byte(body))
			}
		}))
		got, err := ImagePod(pod.URL).Process(t.Context(), []byte("in"), "raster")
		pod.Close()
		if want.Code != "" {
			var no *ImageError
			if !errors.As(err, &no) || no.Code != want.Code || no.Text != want.Text {
				t.Errorf("%d %v %q: %+v, want %+v", status, head, body, err, want)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%d %v %q: %v", status, head, body, err)
		}
		if out := []any{got.MIME, string(got.Data), pointed(got.Width), pointed(got.Height), got.Notes}; plainJSON(t, out) != string(want.Image) {
			t.Errorf("%v: %v, want %s", head, out, want.Image)
		}
	}
	for _, c := range g.Valid {
		var media, start string
		var more int
		var want bool
		scan(t, c, &media, &start, &more, &want)
		family := "raster"
		if media == "image/svg+xml" {
			family = "svg"
		}
		i := &Image{MIME: media, Data: append(unbase(t, start), strings.Repeat("x", more)...)}
		if i.valid(family) != want {
			t.Errorf("%s starting with %q and %d more: %v", media, start, more, !want)
		}
	}
}

func TestImageServiceFails(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // or the server doesn't notice that the client has gone
		<-r.Context().Done()
		panic(http.ErrAbortHandler) // no answer, not even a late one
	}))
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, maxImage+1)) }))
	t.Cleanup(big.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	for _, c := range []struct {
		ctx  context.Context
		at   string
		want string
	}{{ctx, slow.URL, "timeout"}, {t.Context(), big.URL, "too_big"}, {t.Context(), "http://127.0.0.1:1", "unavailable"}, {t.Context(), "http://\x00", "unavailable"}} {
		_, err := ImagePod(c.at).Process(c.ctx, []byte("in"), "svg")
		var no *ImageError
		if !errors.As(err, &no) || no.Code != c.want {
			t.Errorf("%q: %v, want %s", c.at, err, c.want)
		}
	}
	slow.CloseClientConnections()
	slow.Close()
}

type service func() (*Image, error)

func (f service) Process(context.Context, []byte, string) (*Image, error) { return f() }

func TestImagesAtOnce(t *testing.T) {
	inside, release := make(chan bool), make(chan bool)
	s := &Images{Service: service(func() (*Image, error) {
		inside <- true
		<-release
		return nil, errors.New("broken")
	})}
	done := make(chan error)
	for range imagesAtOnce {
		go func() {
			_, _, err := s.Clean(t.Context(), nil, "raster")
			done <- err
		}()
		<-inside
	}
	if _, _, err := s.Clean(t.Context(), nil, "raster"); refusalOf(t, err).Reason != "busy" {
		t.Errorf("one too many: %v", err)
	}
	for range imagesAtOnce {
		release <- true
		if err := <-done; err == nil || err.Error() != "broken" {
			t.Errorf("got %v", err)
		}
	}
	go func() { <-inside; release <- true }()
	if _, _, err := s.Clean(t.Context(), nil, "raster"); err == nil || err.Error() != "broken" {
		t.Errorf("there is room again, but: %v", err)
	}
}

func FuzzUpload(f *testing.F) {
	f.Add([]byte("<svg xmlns='x'>"), "a b.svg", "a picture", true)
	f.Add([]byte("RIFF1234WEBP"), "../é\x00.webp", "<b>", true)
	f.Add([]byte("\xef\xbb\xbf<!doctype html>"), `C:\x\con.html`, "\u202e", false)
	f.Fuzz(func(t *testing.T, data []byte, name, description string, image bool) {
		kind := "reference"
		if image {
			kind = "asset"
		}
		family, ext, err := Sniff(data, kind, name)
		if err == nil && (family == "text") == image {
			t.Errorf("%q is %s for %s", data, family, kind)
		}
		if err == nil && family == "text" && !slices.Contains(referenceExts, ext) {
			t.Errorf("%q has the extension %q", name, ext)
		}
		p := freePath([]*Asset{{Path: freePath(nil, kind, name, "png")}}, kind, name, "png")
		if q, err := CleanPath(p); err != nil || q != p || strings.Count(p, "/") != 1 || strings.Trim(p, "abcdefghijklmnopqrstuvwxyz0123456789-/.") != "" || !OfUploads(p) {
			t.Errorf("%q is stored as %q", name, p)
		}
		if d := CleanDescription(description); strings.ContainsAny(d, "<>\n\r\t\x00") || len([]rune(d)) > MaxDescription {
			t.Errorf("%q became %q", description, d)
		}
		if n := CleanName(name); strings.ContainsAny(n, "<>\n\u202e\u200b") || len([]rune(n)) > maxOriginal {
			t.Errorf("%q became %q", name, n)
		}
	})
}
