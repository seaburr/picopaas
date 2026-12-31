package kaisen

import (
	"cmp"
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
)

// What the package registries say about a package. Port of app/kaisen/pkgindex.py.
//
// NEEDS-SECURITY-REVIEW: next to the requests to a build's own preview, this is the only place where the worker sends something
// over the network that a model chose. The hosts are fixed, and a name has to pass a strict pattern before it becomes one segment
// of the address. Nothing that a registry wrote reaches a model either: only versions and dates that pass a pattern, and
// words of our own.

const (
	maxNpmName    = 214
	maxPyPIName   = 100
	maxRange      = 200     // a longer constraint counts as none
	maxAnswerSize = 8 << 20 // of a registry
	registryTime  = 20 * time.Second
	rememberFor   = 5 * time.Minute
)

var (
	npmName     = regexp.MustCompile(`^(?:@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	pypiName    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	npmVersion  = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})\.(?:0|[1-9][0-9]{0,8})$`) // nothing but stable ones
	pypiVersion = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,8})(?:\.(?:0|[1-9][0-9]{0,8})){1,3}$`)
	isoDate     = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}`)
	npmPart     = regexp.MustCompile(`^v?([0-9]+|[xX*])(?:\.([0-9]+|[xX*]))?(?:\.([0-9]+|[xX*]))?(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
	npmSpaced   = regexp.MustCompile(`(>=|<=|>|<|=|\^|~)` + sp + `+`)
	npmOp       = regexp.MustCompile(`^(>=|<=|>|<|=|\^|~)?(.*)$`)
	pyPart      = regexp.MustCompile(`^(~=|==|!=|>=|<=|>|<)` + sp + `*([0-9]+(?:\.[0-9]+)*)(\.\*)?$`)
)

// Package is what is known about one package. A name that can't be right has the status "invalid" and nothing else.
type Package struct {
	Ecosystem, Name string
	Status          string // ok, unknown, unavailable or invalid
	Latest          string // stable version
	Published       string // when that was, if the registry says so
	Fits            bool   // the latest runs on what previews have
	Newest          string // that does
}

// Registry looks packages up.
type Registry interface {
	Look(ctx context.Context, ecosystem, name string) Package
}

// packageName is the one spelling of a name, or "" if it isn't one.
func packageName(ecosystem, name string) string {
	switch {
	case ecosystem == "npm" && len(name) <= maxNpmName && npmName.MatchString(name):
		return name
	case ecosystem == "pypi" && len(name) <= maxPyPIName && pypiName.MatchString(name):
		return strings.ToLower(reqSep.ReplaceAllString(name, "-"))
	}
	return ""
}

// version is one as numbers. Missing ones count as 0.
type version []int64

func versionOf(s string) version {
	var out version
	for part := range strings.SplitSeq(s, ".") {
		n, _ := strconv.ParseInt(part, 10, 64) // the largest one if it's larger
		out = append(out, n)
	}
	return out
}

func (v version) at(i int) int64 {
	if i < len(v) {
		return v[i]
	}
	return 0
}

func (v version) compare(o version) int {
	for i := range max(len(v), len(o)) {
		if a, b := v.at(i), o.at(i); a < b {
			return -1
		} else if a > b {
			return 1
		}
	}
	return 0
}

func (v version) meets(op string, o version) bool {
	c := v.compare(o)
	switch op {
	case "=", "==":
		return c == 0
	case "!=":
		return c != 0
	case ">":
		return c > 0
	case ">=":
		return c >= 0
	case "<":
		return c < 0
	default:
		return c <= 0
	}
}

// startsWith compares only as many numbers as o has.
func (v version) startsWith(o version) bool {
	for i := range o {
		if v.at(i) != o[i] {
			return false
		}
	}
	return true
}

type comparator struct {
	op string
	v  version
}

// comparators is what one part of an npm range means. ok is false when it isn't one.
func comparators(op, text string) (out []comparator, ok bool) {
	m := npmPart.FindStringSubmatch(text)
	if m == nil {
		return nil, false
	}
	var v version
	for _, s := range m[1:] {
		if s == "" || strings.Contains("xX*", s) {
			break
		}
		v = append(v, versionOf(s)...)
	}
	if len(v) == 0 {
		return nil, true
	}
	next := func(n int) version { // the first version after all that share n numbers
		w := slices.Clone(v[:n])
		w[n-1]++
		return w
	}
	whole := len(v) == 3
	switch op {
	case "", "=":
		if whole {
			return []comparator{{"=", v}}, true
		}
		return []comparator{{">=", v}, {"<", next(len(v))}}, true
	case ">":
		if !whole {
			return []comparator{{">=", next(len(v))}}, true
		}
	case "<=":
		if !whole {
			return []comparator{{"<", next(len(v))}}, true
		}
	case "~":
		return []comparator{{">=", v}, {"<", next(min(2, len(v)))}}, true
	case "^":
		n := slices.IndexFunc(v, func(x int64) bool { return x != 0 }) + 1
		if n == 0 {
			n = len(v)
		}
		return []comparator{{">=", v}, {"<", next(n)}}, true
	}
	return []comparator{{op, v}}, true
}

// nodeFits reports whether a package's engines.node admits what previews run on. What we don't understand does: a guess must
// never hold somebody up.
func nodeFits(rule string, major int64) bool {
	if rule == "" || len([]rune(rule)) > maxRange {
		return true
	}
	have := version{major, 9999, 9999}
	for alternative := range strings.SplitSeq(rule, "||") {
		words := strings.FieldsFunc(npmSpaced.ReplaceAllString(clean(alternative), "$1"), pyval.Space)
		all := true
		for i := 0; i < len(words); i++ {
			var parts []comparator
			ok := true
			if i+2 < len(words) && words[i+1] == "-" {
				from, ok1 := comparators(">=", words[i])
				to, ok2 := comparators("<=", words[i+2])
				parts, ok = append(from, to...), ok1 && ok2
				i += 2
			} else if m := npmOp.FindStringSubmatch(words[i]); m != nil {
				parts, ok = comparators(m[1], m[2])
			} else {
				ok = false
			}
			if !ok {
				return true
			}
			all = all && !slices.ContainsFunc(parts, func(c comparator) bool { return !have.meets(c.op, c.v) })
		}
		if all {
			return true
		}
	}
	return false
}

// pythonFits is the same for requires_python.
func pythonFits(rule string, have version) bool {
	if rule == "" || len([]rune(rule)) > maxRange {
		return true
	}
	for part := range strings.SplitSeq(rule, ",") {
		m := pyPart.FindStringSubmatch(clean(part))
		if m == nil {
			return true
		}
		op, v := m[1], versionOf(m[2])
		ok := false
		switch {
		case m[3] != "" && op == "==":
			ok = have.startsWith(v)
		case m[3] != "" && op == "!=":
			ok = !have.startsWith(v)
		case op == "~=":
			ok = have.compare(v) >= 0 && have.startsWith(v[:max(1, len(v)-1)])
		default:
			ok = have.meets(op, v)
		}
		if !ok {
			return false
		}
	}
	return true
}

// chosen picks from the versions, which map to whether they fit.
func chosen(fits map[string]bool, dates map[string]string) Package {
	if len(fits) == 0 {
		return Package{Status: "unknown"}
	}
	p := Package{Status: "ok"}
	newer := func(v, than string) bool { // of 1.0 and 1.0.0, the longer one
		a, b := versionOf(v), versionOf(than)
		return than == "" || a.compare(b) > 0 || a.compare(b) == 0 && len(a) > len(b)
	}
	for v, fit := range fits {
		if newer(v, p.Latest) {
			p.Latest = v
		}
		if fit && newer(v, p.Newest) {
			p.Newest = v
		}
	}
	p.Published, p.Fits = dates[p.Latest], fits[p.Latest]
	return p
}

var runtimePy = version{3, 11, 2}

func readNpm(doc any) Package {
	o, _ := doc.(pyjson.Obj)
	versions, ok := get(o, "versions").(pyjson.Obj)
	if !ok {
		return Package{Status: "unavailable"}
	}
	fits := map[string]bool{}
	for _, kv := range versions {
		about, ok := kv.V.(pyjson.Obj)
		if !ok || !npmVersion.MatchString(kv.K) || truthy(get(about, "deprecated")) {
			continue
		}
		engines, _ := get(about, "engines").(pyjson.Obj)
		fits[kv.K] = nodeFits(text(get(engines, "node")), runtimeNode)
	}
	return chosen(fits, nil) // this form of the answer has no dates
}

func readPyPI(doc any) Package {
	o, _ := doc.(pyjson.Obj)
	releases, ok := get(o, "releases").(pyjson.Obj)
	if !ok {
		return Package{Status: "unavailable"}
	}
	fits, dates := map[string]bool{}, map[string]string{}
	for _, kv := range releases {
		files, ok := kv.V.([]any)
		if !ok || !pypiVersion.MatchString(kv.K) {
			continue
		}
		rule, haveRule, first, n := "", false, "", 0
		for _, f := range files {
			f, ok := f.(pyjson.Obj)
			if !ok || truthy(get(f, "yanked")) {
				continue
			}
			if s, ok := get(f, "requires_python").(string); ok && !haveRule {
				rule, haveRule = s, true
			}
			var at string
			if v := get(f, "upload_time_iso_8601"); truthy(v) {
				at = show(v)
			}
			if n == 0 || at < first {
				first = at
			}
			n++
		}
		if n > 0 {
			fits[kv.K] = pythonFits(rule, runtimePy)
			dates[kv.K] = isoDate.FindString(first)
		}
	}
	return chosen(fits, dates)
}

// PublicRegistries are npm and PyPI. A new one for every check: it remembers the answers for a while.
type PublicRegistries struct {
	NPM, PyPI string // addresses for tests; empty means the real ones
	known     map[[2]string]remembered
}

type remembered struct {
	at time.Time
	p  Package
}

var registryClient = &http.Client{
	Timeout:       registryTime,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport:     &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, ResponseHeaderTimeout: 5 * time.Second, TLSHandshakeTimeout: 3 * time.Second},
}

// Look asks a registry about a name that packageName returned.
func (r *PublicRegistries) Look(ctx context.Context, ecosystem, name string) Package {
	key := [2]string{ecosystem, name}
	if k, ok := r.known[key]; ok && time.Since(k.at) < rememberFor {
		return k.p
	}
	p := r.ask(ctx, ecosystem, name)
	p.Ecosystem, p.Name = ecosystem, name
	if p.Status != "unavailable" { // that may be over the next time
		if r.known == nil {
			r.known = map[[2]string]remembered{}
		}
		r.known[key] = remembered{time.Now(), p}
	}
	return p
}

func (r *PublicRegistries) ask(ctx context.Context, ecosystem, name string) Package {
	none := Package{Status: "unavailable"}
	at, accept, read := cmp.Or(r.PyPI, "https://pypi.org/pypi/")+name+"/json", "application/json", readPyPI
	if ecosystem == "npm" {
		at, accept, read = cmp.Or(r.NPM, "https://registry.npmjs.org/")+url.PathEscape(name), "application/vnd.npm.install-v1+json", readNpm
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, at, nil)
	if err != nil {
		return none
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "picopaas-kaisen-package-steward")
	resp, err := registryClient.Do(req)
	if err != nil {
		return none
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Package{Status: "unknown"}
	}
	if resp.StatusCode != http.StatusOK {
		return none
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerSize+1))
	if err != nil || len(body) > maxAnswerSize {
		return none
	}
	doc, err := pyjson.Unmarshal(body)
	if err != nil {
		return none
	}
	return read(doc)
}

// showPackages is what the model reads. There is no text in it that a registry could choose.
func showPackages(all []Package) string {
	list := []any{}
	for _, p := range all {
		var o pyjson.Obj
		add := func(k, v string) {
			if v != "" {
				o = append(o, pyjson.KV{K: k, V: v})
			}
		}
		add("ecosystem", p.Ecosystem)
		add("name", p.Name)
		add("status", p.Status)
		if p.Status == "ok" {
			add("latest", p.Latest)
			add("published", p.Published)
			o = append(o, pyjson.KV{K: "compatible", V: p.Fits})
			add("latest_compatible", p.Newest)
		}
		list = append(list, o)
	}
	b, err := pyjson.Marshal(list, pyjson.Options{Compact: true, ASCII: true})
	if err != nil {
		return "[]" // only texts and booleans: it can't fail
	}
	return string(b)
}
