// Package objectstore gives each app one bucket and an access key for it, on DigitalOcean Spaces or on Garage. Port of
// app/providers/digitalocean/spaces.py and app/providers/generic/garage.py.
//
// The stores remember nothing: an app's bucket is pp-<id>- and six random characters, and its keys are pp-<id>, with such an
// ending after a rotation.
package objectstore

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/s3"
)

// Creds are what an app needs to use its bucket.
type Creds struct{ Endpoint, Region, Bucket, KeyID, Secret string }

// Store manages the apps' buckets.
type Store interface {
	Create(ctx context.Context, app int64) (*Creds, error)
	// Delete removes the bucket with all that is in it, and the keys.
	Delete(ctx context.Context, app int64) error
	Size(ctx context.Context, app int64) (int64, error)
	Usage(ctx context.Context, app int64) (*Usage, error)
	// DeleteObjects removes the objects whose keys start with prefix, at most limit of them. An app that is over its limit
	// can't do that itself. more reports that some are left.
	DeleteObjects(ctx context.Context, app int64, prefix string, limit int) (deleted int, more bool, err error)
	// Presign returns a URL to GET one object, or to PUT one of exactly size bytes.
	Presign(ctx context.Context, app int64, method, key string, size int64, expires time.Duration) (string, error)
	// SetReadOnly stops or allows writes. Where that takes a new key, it returns it: store it, then call RevokeOthers.
	SetReadOnly(ctx context.Context, app int64, on bool) (*Creds, error)
	// Rotate makes a new key with the rights of current, the stored one: an app can have an older one with other rights for a
	// while. The old one works until RevokeOthers.
	Rotate(ctx context.Context, app int64, current string) (*Creds, error)
	// RevokeOthers deletes all keys but keep. It does nothing while that one is younger than wait: pods may be starting with it.
	RevokeOthers(ctx context.Context, app int64, keep string, wait time.Duration) error
	DeleteKey(ctx context.Context, id string) error
}

// Usage says what fills a bucket.
type Usage struct {
	Size, Objects int64
	Top           []Prefix // the biggest folders at the top; "" is the files outside any
}

// Prefix is a folder at the top of a bucket.
type Prefix struct {
	Name          string
	Size, Objects int64
}

const (
	scanMax     = 50000 // objects that Usage looks at
	topMax      = 5
	httpTimeout = 20 * time.Second
)

var (
	errNoBucket = errors.New("the app has no bucket")
	errNoKey    = errors.New("the app has no access key")
	errKey      = errors.New("the object store returned no key")
)

func keyName(app int64) string { return fmt.Sprintf("pp-%d", app) }

func suffixed(app int64) string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 6)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			panic(err) // crypto/rand doesn't fail
		}
		b[i] = letters[n.Int64()]
	}
	return keyName(app) + "-" + string(b)
}

func isKeyOf(app int64, name string) bool {
	return name == keyName(app) || strings.HasPrefix(name, keyName(app)+"-")
}

// api is a JSON API with a token.
type api struct {
	name, base, token string
	http              *http.Client
}

func (a *api) call(ctx context.Context, method, path string, q url.Values, body, into any) error {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(b)
	}
	at := a.base + path
	if q != nil {
		at += "?" + q.Encode()
	}
	r, err := http.NewRequestWithContext(ctx, method, at, in)
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+a.token)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 { // its body may repeat what we sent
		return fmt.Errorf("%s %s %s: %d", a.name, method, path, resp.StatusCode)
	}
	if into == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil && err != io.EOF {
		return fmt.Errorf("%s %s %s: %w", a.name, method, path, err)
	}
	return nil
}

// objects is what both stores do through S3 with the platform's own key.
type objects struct {
	s3     *s3.Client
	bucket func(ctx context.Context, app int64) (string, error) // "" when there is none
}

func (o *objects) each(ctx context.Context, bucket, prefix string, fn func([]s3.Object) (stop bool, err error)) error {
	for after := ""; ; {
		found, next, err := o.s3.List(ctx, bucket, prefix, after)
		if err != nil {
			return err
		}
		if stop, err := fn(found); err != nil || stop || next == "" {
			return err
		}
		after = next
	}
}

func (o *objects) delete(ctx context.Context, bucket string, found []s3.Object) (int, error) {
	if len(found) == 0 {
		return 0, nil
	}
	failed, err := o.s3.Delete(ctx, bucket, found)
	if err == nil && failed > 0 {
		err = fmt.Errorf("%d objects could not be deleted", failed)
	}
	return len(found) - failed, err
}

func (o *objects) empty(ctx context.Context, bucket string) error {
	return o.each(ctx, bucket, "", func(found []s3.Object) (bool, error) {
		_, err := o.delete(ctx, bucket, found)
		return false, err
	})
}

func (o *objects) Usage(ctx context.Context, app int64) (*Usage, error) {
	u := &Usage{Top: []Prefix{}}
	bucket, err := o.bucket(ctx, app)
	if err != nil || bucket == "" {
		return u, err
	}
	at := map[string]int{}
	err = o.each(ctx, bucket, "", func(found []s3.Object) (bool, error) {
		for _, f := range found {
			if u.Objects == scanMax {
				return true, nil
			}
			name, _, folder := strings.Cut(f.Key, "/")
			if name += "/"; !folder {
				name = ""
			}
			i, ok := at[name]
			if !ok {
				i = len(u.Top)
				at[name], u.Top = i, append(u.Top, Prefix{Name: name})
			}
			u.Size, u.Objects = u.Size+f.Size, u.Objects+1
			u.Top[i].Size, u.Top[i].Objects = u.Top[i].Size+f.Size, u.Top[i].Objects+1
		}
		return false, nil
	})
	slices.SortStableFunc(u.Top, func(a, b Prefix) int { return cmp.Compare(b.Size, a.Size) })
	u.Top = u.Top[:min(topMax, len(u.Top))]
	return u, err
}

func (o *objects) DeleteObjects(ctx context.Context, app int64, prefix string, limit int) (deleted int, more bool, err error) {
	bucket, err := o.bucket(ctx, app)
	if err != nil || bucket == "" {
		return 0, false, err
	}
	err = o.each(ctx, bucket, prefix, func(found []s3.Object) (bool, error) {
		if room := limit - deleted; len(found) > room {
			found, more = found[:room], true
		}
		n, err := o.delete(ctx, bucket, found)
		deleted += n
		return more, err
	})
	return deleted, more, err
}

func (o *objects) Presign(ctx context.Context, app int64, method, key string, size int64, expires time.Duration) (string, error) {
	bucket, err := o.bucket(ctx, app)
	if err != nil {
		return "", err
	}
	if bucket == "" {
		return "", errNoBucket
	}
	return o.s3.Presign(method, bucket, key, size, expires)
}

// --- Spaces ---

// Spaces is DigitalOcean's object store. Its keys are made by another API, and a key's rights can't be changed: to stop an
// app from writing, it gets another key.
type Spaces struct {
	objects
	api api
}

const digitalOcean = "https://api.digitalocean.com"

// NewSpaces takes the platform's key for the buckets and its token for the keys.
func NewSpaces(region, token, keyID, secret string) *Spaces {
	hc := &http.Client{Timeout: httpTimeout}
	s := &Spaces{api: api{"DigitalOcean", digitalOcean, token, hc}}
	s.objects = objects{&s3.Client{Endpoint: "https://" + region + ".digitaloceanspaces.com", Region: region, KeyID: keyID, Secret: secret, HTTP: hc}, s.find}
	return s
}

func (s *Spaces) find(ctx context.Context, app int64) (string, error) {
	names, err := s.s3.Buckets(ctx)
	i := slices.IndexFunc(names, func(n string) bool { return strings.HasPrefix(n, keyName(app)+"-") })
	if i < 0 {
		return "", err
	}
	return names[i], nil
}

type grant struct {
	Bucket     string `json:"bucket"`
	Permission string `json:"permission"`
}

type spacesKey struct {
	Name   string  `json:"name"`
	ID     string  `json:"access_key,omitempty"`
	Secret string  `json:"secret_key,omitempty"`
	Grants []grant `json:"grants"`
	Made   string  `json:"created_at,omitempty"`
}

// age is endless if DigitalOcean doesn't say when the key was made, so that nothing waits for it.
func (k *spacesKey) age() time.Duration {
	made, err := time.Parse(time.RFC3339, k.Made)
	if err != nil {
		return math.MaxInt64
	}
	return time.Since(made)
}

func (k *spacesKey) writes() bool { return len(k.Grants) > 0 && k.Grants[0].Permission == "readwrite" }

// keys are all of an app's. There is more than one when the old one wasn't revoked yet.
func (s *Spaces) keys(ctx context.Context, app int64) (out []spacesKey, err error) {
	const page = 200
	for n := 1; ; n++ {
		var l struct{ Keys []spacesKey }
		if err := s.api.call(ctx, http.MethodGet, "/v2/spaces/keys", url.Values{"page": {strconv.Itoa(n)}, "per_page": {strconv.Itoa(page)}}, nil, &l); err != nil {
			return nil, err
		}
		for _, k := range l.Keys {
			if isKeyOf(app, k.Name) {
				out = append(out, k)
			}
		}
		if len(l.Keys) < page {
			return out, nil
		}
	}
}

func (s *Spaces) newKey(ctx context.Context, name, bucket, permission string) (*Creds, error) {
	var out struct{ Key spacesKey }
	if err := s.api.call(ctx, http.MethodPost, "/v2/spaces/keys", nil, spacesKey{Name: name, Grants: []grant{{bucket, permission}}}, &out); err != nil {
		return nil, err
	}
	if out.Key.ID == "" || out.Key.Secret == "" {
		return nil, errKey
	}
	return &Creds{s.s3.Endpoint, s.s3.Region, bucket, out.Key.ID, out.Key.Secret}, nil
}

func (s *Spaces) Create(ctx context.Context, app int64) (*Creds, error) {
	bucket := suffixed(app)
	if err := s.s3.CreateBucket(ctx, bucket); err != nil {
		return nil, err
	}
	c, err := s.newKey(ctx, keyName(app), bucket, "readwrite")
	if err != nil {
		return nil, errors.Join(err, s.s3.DeleteBucket(context.WithoutCancel(ctx), bucket))
	}
	return c, nil
}

func (s *Spaces) Delete(ctx context.Context, app int64) error {
	if err := s.RevokeOthers(ctx, app, "", 0); err != nil {
		return err
	}
	bucket, err := s.find(ctx, app)
	if err != nil || bucket == "" {
		return err
	}
	if err := s.empty(ctx, bucket); err != nil {
		return err
	}
	return s.s3.DeleteBucket(ctx, bucket)
}

func (s *Spaces) Size(ctx context.Context, app int64) (n int64, err error) {
	bucket, err := s.find(ctx, app)
	if err != nil || bucket == "" {
		return 0, err
	}
	err = s.each(ctx, bucket, "", func(found []s3.Object) (bool, error) {
		for _, f := range found {
			n += f.Size
		}
		return false, nil
	})
	return n, err
}

func (s *Spaces) swap(ctx context.Context, app int64, permission func(keys []spacesKey) string) (*Creds, error) {
	keys, err := s.keys(ctx, app)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 || len(keys[0].Grants) == 0 {
		return nil, errNoKey
	}
	p := permission(keys)
	if p == "" {
		return nil, nil
	}
	return s.newKey(ctx, suffixed(app), keys[0].Grants[0].Bucket, p)
}

func (s *Spaces) SetReadOnly(ctx context.Context, app int64, on bool) (*Creds, error) {
	want := "readwrite"
	if on {
		want = "read"
	}
	return s.swap(ctx, app, func(keys []spacesKey) string {
		if len(keys) == 1 && keys[0].Grants[0].Permission == want {
			return ""
		}
		return want // with several keys, revoking the others cleans up
	})
}

func (s *Spaces) Rotate(ctx context.Context, app int64, current string) (*Creds, error) {
	return s.swap(ctx, app, func(keys []spacesKey) string {
		write := true // if the current key is gone, the new one may write only if every key can
		for _, k := range keys {
			if k.ID == current {
				write = k.writes()
				break
			}
			write = write && k.writes()
		}
		if write {
			return "readwrite"
		}
		return "read"
	})
}

func (s *Spaces) RevokeOthers(ctx context.Context, app int64, keep string, wait time.Duration) error {
	keys, err := s.keys(ctx, app)
	if i := slices.IndexFunc(keys, func(k spacesKey) bool { return k.ID == keep }); wait > 0 && i >= 0 && keys[i].age() < wait {
		return err
	}
	for _, k := range keys {
		if err == nil && k.ID != keep {
			err = s.DeleteKey(ctx, k.ID)
		}
	}
	return err
}

func (s *Spaces) DeleteKey(ctx context.Context, id string) error {
	return s.api.call(ctx, http.MethodDelete, "/v2/spaces/keys/"+url.PathEscape(id), nil, nil, nil)
}

// --- Garage ---

// Garage is the object store of a platform that runs somewhere else. A key's rights can be changed.
type Garage struct {
	objects
	api api
}

// NewGarage takes the address and token of its administration, and the platform's key for its S3 endpoint.
func NewGarage(adminURL, token, endpoint, region, keyID, secret string) *Garage {
	hc := &http.Client{Timeout: httpTimeout}
	g := &Garage{api: api{"Garage", strings.TrimRight(adminURL, "/") + "/v2/", token, hc}}
	g.objects = objects{&s3.Client{Endpoint: strings.TrimRight(endpoint, "/"), Region: region, KeyID: keyID, Secret: secret, PathStyle: true, HTTP: hc},
		func(ctx context.Context, app int64) (string, error) {
			_, name, err := g.find(ctx, app)
			return name, err
		}}
	return g
}

func (g *Garage) find(ctx context.Context, app int64) (id, name string, err error) {
	var all []struct {
		ID            string
		GlobalAliases []string
	}
	err = g.api.call(ctx, http.MethodGet, "ListBuckets", nil, nil, &all)
	for _, b := range all {
		for _, n := range b.GlobalAliases {
			if strings.HasPrefix(n, keyName(app)+"-") {
				return b.ID, n, nil
			}
		}
	}
	return "", "", err
}

func (g *Garage) keys(ctx context.Context, app int64) (ids []string, err error) {
	var all []struct{ ID, Name string }
	err = g.api.call(ctx, http.MethodGet, "ListKeys", nil, nil, &all)
	for _, k := range all {
		if isKeyOf(app, k.Name) {
			ids = append(ids, k.ID)
		}
	}
	return ids, err
}

type rights struct {
	Read  bool `json:"read,omitempty"`
	Write bool `json:"write,omitempty"`
	Owner bool `json:"owner,omitempty"`
}

// grant gives a key exactly these rights: to read, and to write or not.
func (g *Garage) grant(ctx context.Context, bucket, key string, write bool) error {
	set := func(action string, r rights) error {
		return g.api.call(ctx, http.MethodPost, action, nil, map[string]any{"bucketId": bucket, "accessKeyId": key, "permissions": r}, nil)
	}
	if err := set("AllowBucketKey", rights{Read: true, Write: write}); err != nil {
		return err
	}
	return set("DenyBucketKey", rights{Write: !write, Owner: true})
}

type garageKey struct {
	ID     string `json:"accessKeyId"`
	Secret string `json:"secretAccessKey"`
}

func (g *Garage) newKey(ctx context.Context, name, bucketID, bucket string, write bool) (*Creds, error) {
	var k garageKey
	if err := g.api.call(ctx, http.MethodPost, "CreateKey", nil, map[string]string{"name": name}, &k); err != nil {
		return nil, err
	}
	if k.ID == "" || k.Secret == "" {
		return nil, errKey
	}
	if err := g.grant(ctx, bucketID, k.ID, write); err != nil {
		return nil, errors.Join(err, g.DeleteKey(context.WithoutCancel(ctx), k.ID))
	}
	return &Creds{g.s3.Endpoint, g.s3.Region, bucket, k.ID, k.Secret}, nil
}

func (g *Garage) deleteBucket(ctx context.Context, id string) error {
	return g.api.call(ctx, http.MethodPost, "DeleteBucket", url.Values{"id": {id}}, nil, nil)
}

func (g *Garage) Create(ctx context.Context, app int64) (*Creds, error) {
	name := suffixed(app)
	var b struct{ ID string }
	if err := g.api.call(ctx, http.MethodPost, "CreateBucket", nil, map[string]string{"globalAlias": name}, &b); err != nil {
		return nil, err
	}
	undo := context.WithoutCancel(ctx)
	c, err := g.newKey(ctx, keyName(app), b.ID, name, true)
	if err != nil {
		return nil, errors.Join(err, g.deleteBucket(undo, b.ID))
	}
	if err := g.grant(ctx, b.ID, g.s3.KeyID, true); err != nil { // the platform's own key, for all that goes through S3
		return nil, errors.Join(err, g.DeleteKey(undo, c.KeyID), g.deleteBucket(undo, b.ID))
	}
	return c, nil
}

func (g *Garage) Delete(ctx context.Context, app int64) error {
	if err := g.RevokeOthers(ctx, app, "", 0); err != nil {
		return err
	}
	id, name, err := g.find(ctx, app)
	if err != nil || id == "" {
		return err
	}
	if err := g.empty(ctx, name); err != nil {
		return err
	}
	return g.deleteBucket(ctx, id)
}

func (g *Garage) Size(ctx context.Context, app int64) (int64, error) {
	id, _, err := g.find(ctx, app)
	if err != nil || id == "" {
		return 0, err
	}
	var b struct{ Bytes int64 }
	err = g.api.call(ctx, http.MethodGet, "GetBucketInfo", url.Values{"id": {id}}, nil, &b)
	return b.Bytes, err
}

// both returns an app's bucket and keys, which it needs both of.
func (g *Garage) both(ctx context.Context, app int64) (id, name string, keys []string, err error) {
	if keys, err = g.keys(ctx, app); err != nil {
		return "", "", nil, err
	}
	if id, name, err = g.find(ctx, app); err == nil && (id == "" || len(keys) == 0) {
		err = errNoKey
	}
	return id, name, keys, err
}

// SetReadOnly changes the keys the app has, so there is never a new one.
func (g *Garage) SetReadOnly(ctx context.Context, app int64, on bool) (*Creds, error) {
	id, _, keys, err := g.both(ctx, app)
	for _, k := range keys {
		if err == nil {
			err = g.grant(ctx, id, k, !on)
		}
	}
	return nil, err
}

// Rotate gives the new key the right to write only if every old one has it (K65).
func (g *Garage) Rotate(ctx context.Context, app int64, _ string) (*Creds, error) {
	id, name, keys, err := g.both(ctx, app)
	if err != nil {
		return nil, err
	}
	write := true
	for _, k := range keys {
		var info struct {
			Buckets []struct {
				ID          string
				Permissions rights
			}
		}
		if err := g.api.call(ctx, http.MethodGet, "GetKeyInfo", url.Values{"id": {k}}, nil, &info); err != nil {
			return nil, err
		}
		can := false
		for _, b := range info.Buckets {
			can = can || b.ID == id && b.Permissions.Write
		}
		write = write && can
	}
	return g.newKey(ctx, suffixed(app), id, name, write)
}

// RevokeOthers doesn't wait: a limit changes the rights of the key that the pods already have.
func (g *Garage) RevokeOthers(ctx context.Context, app int64, keep string, _ time.Duration) error {
	keys, err := g.keys(ctx, app)
	for _, k := range keys {
		if err == nil && k != keep {
			err = g.DeleteKey(ctx, k)
		}
	}
	return err
}

func (g *Garage) DeleteKey(ctx context.Context, id string) error {
	return g.api.call(ctx, http.MethodPost, "DeleteKey", url.Values{"id": {id}}, nil, nil)
}
