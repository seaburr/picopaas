package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/servicetest"
)

// redPicture is a picture that the stand-in for the image service knows.
var redPicture = picture("red.png")

func picture(name string) string {
	s, err := servicetest.Load("../../parity/services.json")
	if err != nil {
		panic(err)
	}
	i := slices.IndexFunc(s.Pictures, func(p servicetest.Picture) bool { return p.Name == name })
	return string(s.Pictures[i].Input)
}

const uploadsHere = "/kaisen/builds/1/uploads"

func TestUploadsWithoutLength(t *testing.T) {
	c, two, _ := builders(t, nil)
	send := func(body io.Reader, length int64) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", uploadsHere+"?kind=reference&filename=a.txt", body)
		r.ContentLength = length
		r.Header.Set("Cookie", two)
		w := httptest.NewRecorder()
		c.api.ServeHTTP(w, r)
		return w
	}
	for _, x := range []struct {
		name   string
		body   io.Reader
		length int64
		status int
		text   string
	}{
		{"told too big", strings.NewReader("x"), 5 << 20, 413, "That file is 5.0 MB. The most allowed is 4 MB; make it smaller and try again."},
		{"too big without a word", io.LimitReader(endless{}, 5<<20), -1, 413, "That file is too large. The most allowed is 4 MB; make it smaller and try again."},
		{"cut off", io.MultiReader(strings.NewReader("half"), broken{}), -1, 400, "The file didn't arrive completely. Try again."},
		{"in chunks", strings.NewReader("a text"), -1, 201, `"path":"references/a-2.txt"`},
	} {
		if w := send(x.body, x.length); w.Code != x.status || !strings.Contains(w.Body.String(), x.text) {
			t.Errorf("%s: %d %s", x.name, w.Code, w.Body)
		}
	}
	if n := c.text("SELECT COUNT(*) FROM kaisen_assets"); n != "3" {
		t.Errorf("%s files are stored", n)
	}
}

type endless struct{}

func (endless) Read(b []byte) (int, error) { return len(b), nil }

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, errors.New("gone") }

// What a browser gets of an upload can't run as a page of ours, and its name can't break out of the header.
func TestUploadContentIsHarmless(t *testing.T) {
	c, two, _ := builders(t, nil)
	for id, want := range map[string]string{"1": `inline; filename="a.png"`, "2": `attachment; filename="a.txt"`} {
		w := c.want(200, c.do("GET", uploadsHere+"/"+id+"/content", "", "Cookie", two))
		h := w.Header()
		if h.Get("Content-Disposition") != want || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") != uploadPolicy || h.Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s: %v", id, h)
		}
	}
	c.want(201, c.do("POST", uploadsHere+"?kind=reference&filename="+escape("x\"\r\nSet-Cookie: a=b/../\u202e.txt"), "x", "Cookie", two))
	name := c.text("SELECT path FROM kaisen_assets ORDER BY id DESC LIMIT 1")
	if strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-./") != "" || strings.Contains(name, "..") {
		t.Errorf("stored as %q", name)
	}
}

// during is an image service that something else happens under.
type during struct {
	kaisen.ImageService
	do func()
}

func (d during) Process(ctx context.Context, data []byte, family string) (*kaisen.Image, error) {
	d.do()
	return d.ImageService.Process(ctx, data, family)
}

// The image service takes its time, and nothing is locked then: what changed meanwhile counts.
func TestUploadsWhileThingsChange(t *testing.T) {
	c, two, _ := builders(t, nil)
	for _, x := range []struct {
		method, path, change string
		status               int
	}{
		{"PUT", "/1", "UPDATE kaisen_runs SET status = 'queued'", 409},
		{"PUT", "/1", "DELETE FROM kaisen_assets", 404},
		{"PUT", "/1", "UPDATE kaisen_assets SET size = 6291456 WHERE id = 1", 200},
		{"POST", "?kind=asset&filename=b.png", "UPDATE kaisen_assets SET size = 6291456 WHERE id = 1", 403},
		{"POST", "?kind=asset&filename=b.png", "INSERT INTO kaisen_files (build_id, path, content, size) VALUES (1, 'uploads/b.png', 'x', 1)", 409},
		{"POST", "?kind=asset&filename=b.png", "UPDATE kaisen_builds SET deleted_at = '2026-01-01 00:00:00' WHERE id = 1", 404},
	} {
		c.building()
		c.api.images.Service = during{c.services, func() { c.exec(x.change) }}
		if w := c.do(x.method, uploadsHere+x.path, redPicture, "Cookie", two); w.Code != x.status {
			t.Errorf("%s while %s: %d %s, want %d", x.method, x.change, w.Code, w.Body, x.status)
		}
	}
}

// Many files at once: no two get the same path and the limit of a build holds, whatever the database.
func TestUploadsTogether(t *testing.T) {
	c, two, _ := builders(t, nil)
	var wait sync.WaitGroup
	codes := make([]int, 24)
	for i := range codes {
		wait.Go(func() {
			codes[i] = c.do("POST", uploadsHere+"?kind=reference&filename=same.txt", "x", "Cookie", two).Code
		})
	}
	wait.Wait()
	count := map[int]int{}
	for _, code := range codes {
		count[code]++
	}
	if count[201] != 18 || count[403] != 6 {
		t.Errorf("the answers were %v", count)
	}
	if n := c.text("SELECT COUNT(DISTINCT path) FROM kaisen_assets WHERE build_id = 1"); n != "20" {
		t.Errorf("%s paths", n)
	}
}

// The limit counts refused files too, for the user, the project and the address.
func TestUploadLimit(t *testing.T) {
	c, two, _ := builders(t, nil)
	last := 0
	for range 31 {
		last = c.do("POST", uploadsHere+"?kind=x", "x", "Cookie", two).Code
	}
	if last != 429 {
		t.Errorf("the 31st try got %d", last)
	}
}
