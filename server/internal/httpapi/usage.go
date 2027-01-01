package httpapi

import (
	"cmp"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

// What an app's database and bucket hold, access to the bucket's files, and new credentials. Port of app/routers/usage.py and of
// rotate-credentials in app/routers/apps.py.
//
// An app over its limit has a key that can only read, so it can't delete files itself. The platform does that for it.

const (
	deleteMax = 5000 // files that one request deletes

	linkFor, linkForMax = 600, 3600 // seconds that a link to a file works
	linksPerMinute      = 30        // for each user
	fileKeyMax          = 512

	noBucket    = "This app has no storage bucket."
	unavailable = "Couldn't reach the service to check usage right now. Try again in a moment."
	notRotated  = "Couldn't rotate the credentials, so the old ones still work. Try again; if it keeps failing, ask an administrator."
)

// linkLimit counts the links each user asked for in the last minute, in this process.
type linkLimit struct {
	mu  sync.Mutex
	hit map[int64][]time.Time
}

func (l *linkLimit) allow(user int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hit == nil {
		l.hit = map[int64][]time.Time{}
	}
	hits := l.hit[user]
	for len(hits) > 0 && time.Since(hits[0]) > time.Minute {
		hits = hits[1:]
	}
	if ok := len(hits) < linksPerMinute; !ok {
		l.hit[user] = hits
		return false
	}
	l.hit[user] = append(hits, time.Now())
	return true
}

var slashes = regexp.MustCompile(`/{2,}`)

// fileKey checks the name of a file in a bucket and brings it into one form.
func fileKey(key string) (string, string) {
	key = norm.NFC.String(key)
	switch n := utf8.RuneCountInString(key); {
	case n < 1 || n > fileKeyMax:
		return "", "Object key must be 1 to 512 characters."
	case strings.HasPrefix(key, "/") || strings.Contains(key, "\\") || strings.ContainsFunc(key, unicode.IsControl):
		return "", "Object key can't start with '/', contain a backslash or control characters."
	case strings.Contains(key, ".."):
		return "", "Object key can't contain '..'."
	}
	return slashes.ReplaceAllString(key, "/"), ""
}

func (s *Server) bucket(r *request, a *store.App) (*store.Bucket, error) {
	b, err := store.Buckets(r.Context(), s.db, "app_id = ?", a.ID)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, fail(404, noBucket)
	}
	return b[0], nil
}

// fileLink returns a link that uploads or downloads one file without a key.
func (s *Server) fileLink(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var method, key string
	var size, seconds int64
	if e2 == nil {
		method, _ = m.OneOf("method", true, false, "PUT", "GET")
		key, _ = m.Str("key", pyval.Str{Required: true})
		var sized bool
		size, sized = m.Int("content_length", false, true, 1, math.MaxInt64)
		seconds, _ = m.Int("expires_seconds", false, false, 1, linkForMax)
		e2 = m.Done(func() (problem string) {
			if key, problem = fileKey(key); problem == "" && method == "PUT" && !sized {
				return "content_length (bytes) is required for PUT."
			}
			return problem
		})
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	seconds = cmp.Or(seconds, linkFor)
	a, err := s.managed(r, id)
	if err != nil {
		return nil, err
	}
	b, err := s.bucket(r, a)
	if err != nil {
		return nil, err
	}
	upload := method == "PUT"
	if upload && r.scope == "read" {
		return nil, fail(403, "This API key is read-only. Create a full-access key to upload.")
	}
	if upload && b.Over {
		return nil, fail(409, "Your bucket is over its size cap and read-only. Delete objects first (picopaas storage-delete).")
	}
	if !s.links.allow(r.user.ID) {
		return nil, fail(429, "Too many transfer links requested. Wait a minute and try again.")
	}
	ctx := r.Context()
	unsigned := func(err error) (*response, error) {
		slog.Warn("making a link to a file failed", "app", id, "err", err)
		return nil, fail(502, "Couldn't create the transfer link right now. Try again in a moment.")
	}
	objects := s.work.Objects
	if objects == nil {
		return unsigned(nil)
	}
	headers, logged := pyjson.Obj{}, "-"
	if upload {
		used, err := objects.Size(ctx, id)
		if err != nil {
			return unsigned(err)
		}
		left := s.rules.Effective(ctx, a).StorageQuotaMB<<20 - used
		if left <= 0 {
			return nil, fail(409, "Your bucket is at its size cap. Delete objects first.")
		}
		if size > left {
			return nil, fail(413, fmt.Sprintf("That file is %d bytes but only %d bytes remain in your bucket quota.", size, left))
		}
		headers = pyjson.Obj{{K: "Content-Length", V: strconv.FormatInt(size, 10)}} // it is part of the signature
	}
	if size > 0 {
		logged = strconv.FormatInt(size, 10)
	}
	if !upload {
		size = 0
	}
	link, err := objects.Presign(ctx, id, method, key, size, time.Duration(seconds)*time.Second)
	if err != nil {
		return unsigned(err)
	}
	s.db.Audit(ctx, r.user, "", "storage.presign", "app", id, fmt.Sprintf("method=%s key=%s size=%s", method, store.Cut(key, 150), logged))
	return &response{status: 200, value: pyjson.Obj{{K: "url", V: link}, {K: "method", V: method}, {K: "headers", V: headers},
		{K: "expires_at", V: zulu(time.Now().Add(time.Duration(seconds) * time.Second))}, {K: "key", V: key}}}, nil
}

func (s *Server) databaseUsage(r *request, a *store.App) (*response, error) {
	ctx := r.Context()
	d, err := store.Databases(ctx, s.db, "d.app_id = ?", a.ID)
	if err != nil {
		return nil, err
	}
	if len(d) == 0 {
		return nil, fail(404, "This app has no database.")
	}
	size, err := s.work.DatabaseSize(ctx, d[0])
	if err != nil {
		slog.Warn("measuring a database failed", "app", a.ID, "err", err)
		return nil, fail(502, unavailable)
	}
	if err := store.DatabaseSize(ctx, s.db, a.ID, size); err != nil {
		return nil, err
	}
	limit := s.rules.Effective(ctx, a).DBQuotaMB << 20
	return &response{status: 200, value: usageOut(&store.Usage{Size: size, Over: size > limit}, limit)}, nil
}

func (s *Server) storageUsage(r *request, a *store.App) (*response, error) {
	if _, err := s.bucket(r, a); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if s.work.Objects == nil {
		return nil, fail(502, unavailable)
	}
	u, err := s.work.Objects.Usage(ctx, a.ID)
	if err != nil {
		slog.Warn("measuring a bucket failed", "app", a.ID, "err", err)
		return nil, fail(502, unavailable)
	}
	if err := store.BucketSize(ctx, s.db, a.ID, u.Size); err != nil {
		return nil, err
	}
	top := make([]pyjson.Obj, len(u.Top))
	for i, p := range u.Top {
		top[i] = pyjson.Obj{{K: "prefix", V: p.Name}, {K: "size_bytes", V: p.Size}, {K: "objects", V: p.Objects}}
	}
	limit := s.rules.Effective(ctx, a).StorageQuotaMB << 20
	return &response{status: 200, value: pyjson.Obj{{K: "size_bytes", V: u.Size}, {K: "limit_bytes", V: limit}, {K: "over_quota", V: u.Size > limit},
		{K: "objects", V: u.Objects}, {K: "top_prefixes", V: top}}}, nil
}

// deleteFiles deletes the files whose names start with a prefix, or all of them. An app that is below its limit afterwards may
// write again at once.
func (s *Server) deleteFiles(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var prefix string
	var all bool
	if e2 == nil {
		var some bool
		prefix, some = m.Str("prefix", pyval.Str{Nullable: true, Min: 1, Max: 1024})
		all, _ = m.Bool("all", false, false)
		e2 = m.Done(func() string {
			if all == some {
				return `Send exactly one of {"prefix": "..."} or {"all": true}.`
			}
			return ""
		})
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.managed(r, id)
	if err != nil {
		return nil, err
	}
	b, err := s.bucket(r, a)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	undeleted := func(err error) (*response, error) {
		slog.Warn("deleting files failed", "app", id, "err", err)
		return nil, fail(502, "Couldn't delete the objects right now. Try again in a moment.")
	}
	if s.work.Objects == nil {
		return undeleted(nil)
	}
	n, more, err := s.work.Objects.DeleteObjects(ctx, id, prefix, deleteMax)
	if err != nil {
		return undeleted(err)
	}
	size, err := s.work.Objects.Size(ctx, id)
	if err != nil {
		return undeleted(err)
	}
	what := "all"
	if !all {
		what = "prefix=" + store.Cut(prefix, 100)
	}
	s.db.Audit(ctx, r.user, "", "app.storage.delete", "app", id, fmt.Sprintf("%s deleted=%d", what, n))
	if err := s.work.BucketIs(ctx, a, b, size); err != nil { // the files are gone; the next check tries this again
		slog.Warn("storing a bucket's new size failed", "app", id, "err", err)
	}
	return &response{status: 200, value: pyjson.Obj{{K: "deleted", V: n}, {K: "size_bytes", V: size}, {K: "truncated", V: more},
		{K: "over_quota", V: size > s.rules.Effective(ctx, a).StorageQuotaMB<<20}}}, nil
}

// rotate gives an app's database a new password or its bucket a new key, and has the app deployed with it.
func (s *Server) rotate(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var target string
	if e2 == nil {
		target, _ = m.OneOf("target", true, false, "db", "storage")
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.runningApp(r, id)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if target == "db" {
		d, err := store.Databases(ctx, s.db, "d.app_id = ?", id)
		if err != nil {
			return nil, err
		}
		if len(d) == 0 {
			return nil, fail(409, "Your database is still being created. Try again in a minute.")
		}
		err = s.work.RotateDatabase(ctx, d[0])
		if err != nil {
			slog.Error("rotating a database password failed", "app", id, "err", err)
			return nil, fail(502, notRotated)
		}
	} else {
		b, err := store.Buckets(ctx, s.db, "app_id = ?", a.ID)
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			return nil, fail(409, "Your storage bucket is still being created. Try again in a minute.")
		}
		if err := s.work.RotateBucket(ctx, b[0]); err != nil {
			slog.Error("rotating a bucket's key failed", "app", id, "err", err)
			return nil, fail(502, notRotated)
		}
	}
	s.db.Audit(ctx, r.user, "", "app.rotate", "app", id, "target="+target)
	return s.changedApp(ctx, id)
}
