// Package registry reads the metadata of public container images: size, user and digest. It never downloads layers. Port of
// app/providers/registry.py and the checks in app/image_check.py.
package registry

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/netsafe"
	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// Info is what the platform checks about an image.
type Info struct {
	Size   int64  // of the compressed layers, in bytes
	User   string // the USER it runs as
	Digest string // of the linux/amd64 manifest that was read
}

// Images looks images up, with a login if they are private. ErrNoImage is the registry's answer that there is no such image,
// or none for that login. Any other failure means that it couldn't be asked.
type Images interface {
	Inspect(ctx context.Context, ref string, l *Login) (Info, error)
}

const (
	dockerHub    = "registry-1.docker.io"
	callTimeout  = 10 * time.Second
	totalTimeout = 40 * time.Second // of all calls for one image together
	maxRedirects = 5
	maxBody      = 4 << 20 // manifests and image configs are small
)

var (
	ErrNoImage = errors.New("image not found or not public")

	errAddress  = errors.New("image registry not allowed")
	errManifest = errors.New("unsupported image manifest")

	hubNames = []string{"docker.io", "index.docker.io", "registry.hub.docker.com", dockerHub}
	hostRE   = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?(:[0-9]{1,5})?$`)
	repoRE   = regexp.MustCompile(`^[a-z0-9]+([._-]+[a-z0-9]+)*(/[a-z0-9]+([._-]+[a-z0-9]+)*)*$`)
	tagRE    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	paramRE  = regexp.MustCompile(`(\w+)="([^"]*)"`)

	accept = strings.Join([]string{"application/vnd.docker.distribution.manifest.v2+json", "application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.oci.image.manifest.v1+json", "application/vnd.oci.image.index.v1+json"}, ", ")
)

// parse splits [registry/]repository[:tag|@digest] and fills in Docker Hub's short forms.
func parse(ref string) (host, repo, version string, err error) {
	ref = strings.TrimSpace(ref)
	name, version, pinned := strings.Cut(ref, "@")
	if !pinned {
		version = "latest"
		if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
			name, version = name[:i], name[i+1:]
		}
	}
	first, rest, found := strings.Cut(name, "/")
	host, repo = dockerHub, name
	if found && rest != "" && (strings.ContainsAny(first, ".:") || first == "localhost") {
		host, repo = first, rest
		if slices.Contains(hubNames, host) {
			host = dockerHub
		}
	}
	if host == dockerHub && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	if !hostRE.MatchString(host) || !repoRE.MatchString(repo) || pinned && !digestRE.MatchString(version) || !pinned && !tagRE.MatchString(version) {
		return "", "", "", fmt.Errorf("%q is no image reference", ref)
	}
	return host, repo, version, nil
}

// Client asks real registries.
type Client struct{ http *http.Client }

// NewClient returns a client that connects through d.
func NewClient(d *netsafe.Dialer) *Client { return &Client{d.Client(callTimeout)} }

type answer struct {
	status int
	header http.Header
	body   []byte
}

// get follows redirects itself: each hop has to be HTTPS, and the bearer token stays with the host it is for.
func (c *Client) get(ctx context.Context, address string, header http.Header) (*answer, error) {
	header = header.Clone()
	first := ""
	for range maxRedirects + 1 {
		u, err := url.Parse(address)
		if err != nil {
			return nil, err
		}
		if u.Scheme != "https" || u.Host == "" {
			return nil, errAddress
		}
		if first == "" {
			first = u.Host
		} else if u.Host != first {
			header.Del("Authorization")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, err
		}
		req.Header = header
		next, a, err := c.once(req)
		if err != nil || a != nil {
			return a, err
		}
		address = next
	}
	return nil, fmt.Errorf("%w: too many redirects", errAddress)
}

// once makes one request. It returns either the address of a redirect or an answer.
func (c *Client) once(req *http.Request) (string, *answer, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 301, 302, 303, 307, 308:
		if to := resp.Header.Get("Location"); to != "" {
			u, err := req.URL.Parse(to)
			if err != nil {
				return "", nil, err
			}
			return u.String(), nil, nil
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return "", nil, err
	}
	if len(body) > maxBody {
		return "", nil, errors.New("registry response too large")
	}
	return "", &answer{resp.StatusCode, resp.Header, body}, nil
}

// access is the Authorization header for pulling from repo, or "" for a registry that wants none. Without a login it is
// for what everybody may pull.
func (c *Client) access(ctx context.Context, host, repo string, l *Login) (string, error) {
	a, err := c.get(ctx, "https://"+host+"/v2/", http.Header{})
	if err != nil || a.status == 200 {
		return "", err
	}
	if a.status != 401 {
		return "", fmt.Errorf("unexpected answer from %s: HTTP %d", host, a.status)
	}
	if wantsPassword(a.header) {
		if l == nil {
			return "", refused("the registry wants a login", a.status)
		}
		return l.basic(), nil
	}
	params := map[string]string{}
	for _, m := range paramRE.FindAllStringSubmatch(strings.Join(a.header.Values("WWW-Authenticate"), ", "), -1) {
		params[m[1]] = m[2]
	}
	u, err := url.Parse(params["realm"])
	if err != nil || params["realm"] == "" {
		return "", errors.New("registry did not advertise a token realm")
	}
	q := u.Query()
	q.Set("scope", "repository:"+repo+":pull")
	if s, ok := params["service"]; ok {
		q.Set("service", s)
	}
	u.RawQuery = q.Encode()
	h := http.Header{}
	if l != nil { // the registry says who checks its logins, and it gets to know this one anyway
		h.Set("Authorization", l.basic())
	}
	if a, err = c.get(ctx, u.String(), h); err != nil {
		return "", err
	}
	if a.status != 200 {
		return "", refused("token request", a.status)
	}
	doc, err := pyjson.Unmarshal(a.body)
	if err != nil {
		return "", err
	}
	t := cmp.Or(text(doc, "token"), text(doc, "access_token"))
	if t == "" {
		return "", nil
	}
	return "Bearer " + t, nil
}

func get(doc any, name string) any {
	o, _ := doc.(pyjson.Obj)
	v, _ := o.Get(name)
	return v
}

func text(doc any, name string) string {
	s, _ := get(doc, name).(string)
	return s
}

// telling are the fields we decide on. Each may be in an object once, in any spelling (K254).
var telling = []string{"config", "digest", "layers", "manifests", "size", "platform", "os", "architecture", "mediatype", "user"}

func unambiguous(v any) bool {
	switch v := v.(type) {
	case pyjson.Obj:
		seen := map[string]bool{}
		for _, kv := range v {
			for _, name := range telling {
				if strings.EqualFold(kv.K, name) {
					if seen[name] {
						return false
					}
					seen[name] = true
				}
			}
			if !unambiguous(kv.V) {
				return false
			}
		}
	case []any:
		return !slices.ContainsFunc(v, func(x any) bool { return !unambiguous(x) })
	}
	return true
}

func load(body []byte) (pyjson.Obj, error) {
	doc, err := pyjson.UnmarshalAll(body)
	if err != nil {
		return nil, err
	}
	o, ok := doc.(pyjson.Obj)
	if !ok || !unambiguous(o) {
		return nil, errManifest
	}
	return o, nil
}

func digestOf(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func with(access string) http.Header {
	h := http.Header{}
	if access != "" {
		h.Set("Authorization", access)
	}
	return h
}

// manifest fetches one manifest. The digest it returns is of the bytes that came, never a header's word.
func (c *Client) manifest(ctx context.Context, base, version, access string) (doc pyjson.Obj, media, digest string, err error) {
	h := with(access)
	h.Set("Accept", accept)
	a, err := c.get(ctx, base+"/manifests/"+version, h)
	if err != nil {
		return nil, "", "", err
	}
	if a.status != 200 {
		return nil, "", "", refused("manifest", a.status)
	}
	digest = digestOf(a.body)
	said := a.header.Get("Docker-Content-Digest")
	if strings.Contains(version, ":") && digest != version || strings.HasPrefix(said, "sha256:") && digest != said {
		return nil, "", "", errors.New("image content does not match its digest")
	}
	doc, err = load(a.body)
	media, _, _ = strings.Cut(a.header.Get("Content-Type"), ";")
	return doc, strings.TrimSpace(media), digest, err
}

func isIndex(media string) bool {
	return media == "application/vnd.docker.distribution.manifest.list.v2+json" || media == "application/vnd.oci.image.index.v1+json"
}

// amd64 picks the linux/amd64 entry of a multi-arch index, or the first one that isn't an attestation.
func amd64(index pyjson.Obj) (string, error) {
	entries, _ := get(index, "manifests").([]any)
	pick := slices.IndexFunc(entries, func(e any) bool {
		p := get(e, "platform")
		return text(p, "os") == "linux" && text(p, "architecture") == "amd64"
	})
	if pick < 0 {
		pick = max(0, slices.IndexFunc(entries, func(e any) bool { return text(get(e, "platform"), "os") != "unknown" }))
	}
	if len(entries) == 0 || !digestRE.MatchString(text(entries[pick], "digest")) {
		return "", errManifest
	}
	return text(entries[pick], "digest"), nil
}

func size(manifest pyjson.Obj) (total int64, err error) {
	layers, ok := get(manifest, "layers").([]any)
	if !ok {
		return 0, errManifest
	}
	for _, l := range layers {
		n, ok := get(l, "size").(int64)
		if !ok || n <= 0 { // even an empty layer has a few bytes
			return 0, errors.New("a layer has no valid size")
		}
		if total += n; total < 0 {
			return math.MaxInt64, nil
		}
	}
	return total, nil
}

// Digest returns the digest of the image a reference names now: the manifest for our processors, as Inspect does.
func (c *Client) Digest(ctx context.Context, ref string, l *Login) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()
	host, repo, version, err := parse(ref)
	if err != nil {
		return "", err
	}
	access, err := c.access(ctx, host, repo, l)
	if err != nil {
		return "", err
	}
	doc, media, digest, err := c.manifest(ctx, "https://"+host+"/v2/"+repo, version, access)
	if err != nil {
		return "", err
	}
	if _, listed := doc.Get("manifests"); listed || isIndex(media) || isIndex(text(doc, "mediaType")) {
		return amd64(doc)
	}
	return digest, nil
}

// split returns a reference's repository and its tag, or "" and a digest.
func split(ref string) (repo, tag, digest string) {
	repo, digest, pinned := strings.Cut(ref, "@")
	if colon := strings.LastIndex(repo, ":"); colon > strings.LastIndex(repo, "/") {
		repo, tag = repo[:colon], repo[colon+1:]
	}
	switch {
	case pinned:
		tag = ""
	case tag == "":
		tag = "latest"
	}
	return repo, tag, digest
}

// Repository is a reference without its tag or digest.
func Repository(ref string) string {
	repo, _, _ := split(ref)
	return repo
}

// Tag is the tag a reference follows; "" when it names a digest.
func Tag(ref string) string {
	_, tag, _ := split(ref)
	return tag
}

// Pin is the reference to run: the image with the digest that was checked, so that nobody can swap it.
func Pin(ref, digest string) string {
	repo, _, own := split(ref)
	if digest == "" || digest == own {
		return ref
	}
	return repo + "@" + digest
}

// Inspect reads an image's manifest and config.
func (c *Client) Inspect(ctx context.Context, ref string, l *Login) (Info, error) {
	ctx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()
	host, repo, version, err := parse(ref)
	if err != nil {
		return Info{}, err
	}
	access, err := c.access(ctx, host, repo, l)
	if err != nil {
		return Info{}, err
	}
	base := "https://" + host + "/v2/" + repo
	doc, media, digest, err := c.manifest(ctx, base, version, access)
	if err != nil {
		return Info{}, err
	}
	if _, listed := doc.Get("manifests"); listed || isIndex(media) || isIndex(text(doc, "mediaType")) {
		if version, err = amd64(doc); err != nil {
			return Info{}, err
		}
		if doc, _, digest, err = c.manifest(ctx, base, version, access); err != nil {
			return Info{}, err
		}
	}
	total, err := size(doc)
	if err != nil {
		return Info{}, err
	}
	config := text(get(doc, "config"), "digest")
	if !digestRE.MatchString(config) {
		return Info{}, errManifest
	}
	a, err := c.get(ctx, base+"/blobs/"+config, with(access)) // often redirects to object storage
	if err != nil {
		return Info{}, err
	}
	if a.status != 200 {
		return Info{}, refused("config", a.status)
	}
	if digestOf(a.body) != config {
		return Info{}, errors.New("image content does not match its digest")
	}
	image, err := load(bytes.TrimSpace(a.body))
	if err != nil {
		return Info{}, err
	}
	settings, isObj := get(image, "config").(pyjson.Obj)
	name, isText := get(settings, "User").(string)
	if !isObj && get(image, "config") != nil || !isText && get(settings, "User") != nil {
		return Info{}, errManifest
	}
	return Info{Size: total, User: name, Digest: digest}, nil
}
