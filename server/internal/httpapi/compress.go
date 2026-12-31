package httpapi

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"crypto/sha256"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
)

// Compression of the web app's files and of pages, never of what the API answers to a program: that has secrets in it, and how
// well it compresses would tell something about them (BREACH). Port of app/static_cache.py.

const (
	compressFrom = 1000 // bytes
	brotliLevel  = 5
	packedFiles  = 32 // how many results are kept, and how much
	packedBytes  = 8 << 20
)

var acceptsBrotli = regexp.MustCompile(`(?i)(?:^|,)\s*br\s*(?:;\s*q=([0-9.]+))?\s*(?:,|$)`)

// encoding is the one to use for a request, or "".
func encoding(r *http.Request) string {
	all := strings.Join(r.Header.Values("Accept-Encoding"), ", ")
	if m := acceptsBrotli.FindStringSubmatch(all); m != nil {
		if q, err := strconv.ParseFloat(m[1], 64); m[1] == "" || err == nil && q > 0 {
			return "br"
		}
	}
	if strings.Contains(all, "gzip") {
		return "gzip"
	}
	return ""
}

// packed are types that are compressed already.
var packed = []string{"font/woff2", "image/png", "application/gzip", "application/zip", "text/event-stream"}

// compressor holds an answer back until it is complete, and then sends it compressed.
type compressor struct {
	http.ResponseWriter
	how    string
	cache  *packCache
	status int
	direct bool // goes out as it comes
	body   bytes.Buffer
}

func (c *compressor) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *compressor) WriteHeader(status int) {
	if c.status != 0 {
		return
	}
	c.status = status
	h := c.Header()
	kind, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	if status < 200 || status == 204 || status == 206 || status == 304 || h.Get("Content-Encoding") != "" || slices.Contains(packed, kind) {
		c.direct = true
		c.ResponseWriter.WriteHeader(status)
	}
}

func (c *compressor) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.WriteHeader(200)
	}
	if c.direct {
		return c.ResponseWriter.Write(b)
	}
	return c.body.Write(b)
}

// finish sends what was held back.
func (c *compressor) finish() {
	if c.direct || c.status == 0 {
		return
	}
	h, body := c.Header(), c.body.Bytes()
	big := len(body) >= compressFrom
	if big || c.how == "br" {
		vary := "Accept-Encoding"
		if own := h.Get("Vary"); own != "" {
			vary = own + ", " + vary
		}
		h.Set("Vary", vary)
	}
	if big && c.how != "" {
		body = c.cache.pack(c.how, body)
		h.Set("Content-Encoding", c.how)
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	c.ResponseWriter.WriteHeader(c.status)
	_, _ = c.ResponseWriter.Write(body)
}

// packCache keeps compressed files, so that each is compressed once. Files are known by what is in them.
type packCache struct {
	mu   sync.Mutex
	all  map[[32]byte]*list.Element
	used list.List // the last used first
	size int
}

type pack struct {
	key  [32]byte
	data []byte
}

func (c *packCache) pack(how string, body []byte) []byte {
	key := sha256.Sum256(append([]byte(how+" "), body...))
	c.mu.Lock()
	if e := c.all[key]; e != nil {
		defer c.mu.Unlock()
		c.used.MoveToFront(e)
		return e.Value.(*pack).data
	}
	c.mu.Unlock()
	var b bytes.Buffer // writing to it never fails
	if how == "br" {
		w := brotli.NewWriterLevel(&b, brotliLevel)
		_, _ = w.Write(body)
		_ = w.Close()
	} else {
		w := gzip.NewWriter(&b)
		_, _ = w.Write(body)
		_ = w.Close()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.all == nil {
		c.all = map[[32]byte]*list.Element{}
	}
	if c.all[key] == nil {
		c.all[key] = c.used.PushFront(&pack{key, b.Bytes()})
		c.size += b.Len()
	}
	for c.used.Len() > packedFiles || c.size > packedBytes {
		old := c.used.Remove(c.used.Back()).(*pack)
		delete(c.all, old.key)
		c.size -= len(old.data)
	}
	return b.Bytes()
}
