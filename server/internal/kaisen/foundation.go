package kaisen

import (
	"crypto/sha256"
	_ "embed" // the library
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// The app foundation: a library for accounts, sessions and an admin area that the platform lays into builds that ask for it
// in kaisen.json. The builder can read foundation/ but not change it (K195), and the hashes that a preview is checked against
// come from the platform's own copy, never from the build. Port of app/kaisen/appfoundation.py.

const (
	foundationDir = "foundation"
	lockPath      = ".kaisen-foundation.json"
	manifestPath  = "kaisen.json"
	required      = "requirements.txt"
	// NoticePath is a file that only downloads and pushes have.
	NoticePath = "FOUNDATION-DEPLOY.md"

	// AdminSecret is the first sign-in of an app on the foundation, TestSecret the platform's own test account. People can't
	// set these names, and no list shows them.
	AdminSecret   = "KAISEN_ADMIN_PASSWORD"
	TestSecret    = "KAISEN_FOUNDATION_TEST_PASSWORD"
	AdminUsername = "admin"

	// FoundationRefusal answers a builder that tries to change the library.
	FoundationRefusal = ToolError("refused: foundation/ and .kaisen-foundation.json belong to the platform (the app foundation library; you can " +
		"read it but not change it). Extend it through its extension points instead (fd.audit.record, fd.admin_nav, " +
		"register_migration, set_layout; see foundation/README.md), and put your own code in other files. A module " +
		"named foundation next to the package is refused too.")
)

//go:embed foundation.json
var foundationJSON []byte

// library is the platform's copy: made by tools/gen_golden.py from the Python package.
var library = func() (l struct {
	version int64
	files   []pyjson.KV // path and text, in the order they are laid
	hashes  pyjson.Obj
	modules map[string]bool // Python's standard library and what the foundation needs
	pinned  []string        // its requirements
}) {
	v, err := pyjson.Unmarshal(foundationJSON)
	if err != nil {
		panic(err) // built into the program
	}
	all := v.(pyjson.Obj)
	l.version = get(all, "version").(int64)
	l.files = get(all, "files").(pyjson.Obj)
	l.modules = map[string]bool{}
	for _, m := range get(all, "modules").([]any) {
		l.modules[m.(string)] = true
	}
	for _, f := range l.files {
		sum := sha256.Sum256([]byte(f.V.(string)))
		l.hashes = append(l.hashes, pyjson.KV{K: f.K, V: hex.EncodeToString(sum[:])})
		if f.K == foundationDir+"/"+required {
			for _, line := range bareLines(f.V.(string)) {
				if line = clean(line); line != "" && !strings.HasPrefix(line, "#") {
					l.pinned = append(l.pinned, line)
				}
			}
		}
	}
	slices.SortFunc(l.hashes, func(a, b pyjson.KV) int { return strings.Compare(a.K, b.K) })
	return l
}()

func ofLibrary(path string) bool { _, ok := library.hashes.Get(path); return ok }

// lockText lists the library's files and their hashes.
func lockText(version any) string {
	return indented(pyjson.Obj{{K: "files", V: library.hashes}, {K: "version", V: version}}) + "\n"
}

// LockHash is what a preview checks its lock file against.
func LockHash(version any) string {
	sum := sha256.Sum256([]byte(lockText(version)))
	return hex.EncodeToString(sum[:])
}

// OfFoundation reports whether a path belongs to the library, whatever its case, or would hide it from Python.
func OfFoundation(p string) bool {
	n := strings.TrimLeft(lower(normal(strings.ReplaceAll(p, `\`, "/"))), "/")
	first, _, _ := strings.Cut(n, "/")
	return slices.Contains([]string{"foundation", "foundation.py", "foundation.pyc", "foundation.so", "foundation.pyd"}, first) || n == lockPath
}

// manifest reads kaisen.json. An empty one is no manifest.
func manifest(text string) (pyjson.Obj, error) {
	if text == "" {
		return nil, nil
	}
	v, err := pyjson.UnmarshalText(text)
	o, _ := v.(pyjson.Obj)
	return o, err
}

// asks reports whether kaisen.json asks for the foundation, rightly or not.
func asks(text string) bool {
	m, err := manifest(text)
	return err == nil && !off(get(m, "foundation"))
}

// Admit takes the platform's paths out of a whole set of files that asks for the foundation, so a stored or imported one
// can't bring a changed library. Lay adds the platform's copy afterwards.
func Admit(files map[string]string) map[string]string {
	out := maps.Clone(files)
	if asks(files[manifestPath]) {
		maps.DeleteFunc(out, func(p, _ string) bool { return OfFoundation(p) })
	}
	return out
}

// Foundation is how a build uses the library.
type Foundation struct {
	On, Invalid      bool
	Version, Signup  any
	Roles            []any
	Admin, Telemetry any
}

// ParseFoundation reads the "foundation" part of kaisen.json. When something is wrong with it, nothing gets written.
func ParseFoundation(text string) Foundation {
	m, err := manifest(text)
	switch {
	case err != nil:
		return Foundation{Invalid: true}
	case off(get(m, "foundation")):
		return Foundation{}
	case len(foundationProblems(m)) > 0:
		return Foundation{Invalid: true}
	}
	raw, _ := get(m, "foundation").(pyjson.Obj)
	or := func(k string, v any) any {
		if x, ok := raw.Get(k); ok {
			return x
		}
		return v
	}
	return Foundation{On: true, Version: or("version", library.version), Signup: or("signup", "closed"), Roles: or("roles", []any{}).([]any),
		Admin: or("admin", true), Telemetry: or("telemetry", true)}
}

var (
	signups  = []any{"closed", "invite", "open"}
	reserved = []string{"admin", "user"}
	role     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

const maxRoles = 8

// foundationProblems says in plain words what is wrong with the "foundation" part of kaisen.json.
func foundationProblems(m pyjson.Obj) (out []string) {
	v := get(m, "foundation")
	if off(v) {
		return nil
	}
	raw, ok := v.(pyjson.Obj)
	if n, isNumber := number(v); !ok && !(isNumber && v == true && n == 1) {
		return []string{`kaisen.json "foundation" must be an object like {"version": 1, "signup": "closed"}`}
	}
	var unknown []string
	for _, kv := range raw {
		if !slices.Contains([]string{"version", "signup", "roles", "admin", "telemetry"}, kv.K) {
			unknown = append(unknown, kv.K)
		}
	}
	if slices.Sort(unknown); unknown != nil {
		out = append(out, `kaisen.json "foundation" has unknown key(s): `+strings.Join(unknown, ", "))
	}
	if v, ok := raw.Get("version"); ok {
		n, isNumber := number(v)
		if _, isBool := v.(bool); isBool || !isNumber || n != float64(library.version) {
			out = append(out, fmt.Sprintf(`kaisen.json "foundation" version must be one of %d (got %s)`, library.version, repr(v)))
		}
	}
	if v, ok := raw.Get("signup"); ok && !among(signups, v) {
		out = append(out, `kaisen.json "foundation" signup must be one of closed, invite, open`)
	}
	if v, ok := raw.Get("roles"); ok {
		out = append(out, roleProblems(v)...)
	}
	for _, k := range []string{"admin", "telemetry"} {
		if v, ok := raw.Get(k); ok {
			if _, isBool := v.(bool); !isBool {
				out = append(out, `kaisen.json "foundation" `+k+` must be true or false`)
			}
		}
	}
	if get(m, "runtime") != "python" {
		out = append(out, `kaisen.json "foundation" needs "runtime": "python" (the first version is Python/FastAPI)`)
	}
	if d, v := get(m, "database"), get(m, "volume"); (off(d) || d == "") && (off(v) || v == "") {
		out = append(out, `kaisen.json "foundation" needs a "database" or a "volume" (accounts and sessions are stored there)`)
	}
	return out
}

func among(all []any, v any) bool {
	s, ok := v.(string)
	return ok && slices.ContainsFunc(all, func(x any) bool { return x == s })
}

func roleProblems(v any) (out []string) {
	roles, ok := v.([]any)
	if !ok || len(roles) > maxRoles {
		return []string{fmt.Sprintf(`kaisen.json "foundation" roles must be a list of at most %d names`, maxRoles)}
	}
	var bad []string
	seen, twice := map[string]bool{}, false
	for _, r := range roles {
		s, isText := r.(string)
		if !isText || !role.MatchString(s) || slices.Contains(reserved, s) {
			bad = append(bad, repr(r))
		}
		if isText {
			twice = twice || seen[s]
			seen[s] = true
		}
	}
	if bad != nil {
		out = append(out, `kaisen.json "foundation" roles must look like "editor" (lowercase letters, digits, underscore, at most `+
			`32 characters, starting with a letter; admin, user always exist): `+strings.Join(bad[:min(3, len(bad))], ", "))
	}
	if twice {
		out = append(out, `kaisen.json "foundation" roles must not repeat a name`)
	}
	return out
}

// shadowProblem is about a module at the top of the project that Python would import instead of the real one.
func shadowProblem(p string) string {
	first, _, nested := strings.Cut(p, "/")
	stem := first
	if !strings.HasSuffix(p, ".py") {
		return ""
	}
	if !nested {
		stem = strings.TrimSuffix(first, ".py")
	}
	if stem == "" || !library.modules[stem] && !library.modules["~"+lower(stem)] {
		return ""
	}
	return fmt.Sprintf(`"%s" would shadow the Python module "%s" (the app imports it, so yours replaces it). `+
		"Pick another name for your own module.", p, stem)
}

const sp = `[\s\x0b\x1c-\x1f\x{85}\p{Z}]`

var (
	// options of pip that take packages from elsewhere (K220)
	badOption = regexp.MustCompile(`(?i)^` + sp + `*(?:(?:-[iıİ]|--[iıİ]ndex-url|--extra-[iıİ]ndex-url|-f|--f[iıİ]nd-l[iıİ]nks|-e|--ed[iıİ]table)(?:$|[^\p{L}\p{N}_])|(?:g[iıİ]t|hg|svn|bzr)\+)`)
	badSource = regexp.MustCompile(`(?i)(?:^|` + sp + `|[@=])(?:g[iıİ]t\+|hg\+|svn\+|https?://|f[iıİ]le:|ssh://)`)
	reqName   = regexp.MustCompile(`^` + sp + `*([A-Za-z0-9][A-Za-z0-9._-]*)`)
	reqSep    = regexp.MustCompile(`[-_.]+`)
)

// requirement is the package that a line of requirements.txt names, in its one spelling.
func requirement(line string) string {
	m := reqName.FindStringSubmatch(line)
	if m == nil {
		return ""
	}
	return strings.ToLower(reqSep.ReplaceAllString(m[1], "-"))
}

func hostile(line string) bool {
	return badOption.MatchString(line) || requirement(line) != "" && badSource.MatchString(line)
}

// lacking are the library's requirements that a requirements.txt doesn't name.
func lacking(text string) (out []string) {
	have := map[string]bool{}
	for _, line := range bareLines(text) {
		have[requirement(line)] = true
	}
	for _, line := range library.pinned {
		if !have[requirement(line)] {
			out = append(out, line)
		}
	}
	return out
}

// RequirementProblems is what the builder is told about a requirements.txt next to the foundation.
func RequirementProblems(text string) (out []string) {
	for i, line := range bareLines(text) {
		if hostile(line) {
			out = append(out, fmt.Sprintf("requirements.txt line %d: index URLs, find-links, editable installs and git or URL sources "+
				"are not allowed with the foundation (a package from anywhere else could replace a dependency it relies on)", i+1))
		}
	}
	if add := lacking(text); add != nil {
		out = append(out, "requirements.txt is missing the foundation's pinned dependencies: "+strings.Join(add, ", ")+
			" (the platform adds them back on the next deploy; keep them)")
	}
	return out
}

// Change sets a file's text, or deletes the file.
type Change struct {
	Path, Text string
	Delete     bool
}

// Laid is what laying the library into a build changes.
type Laid struct {
	Changes []Change
	Notes   []string // for the builder
	Keep    bool     // files of the builder's own go, so there has to be a restore point first (K208)
}

// Lay puts the platform's copy of the library into a build, or takes it out when kaisen.json no longer asks for it. A build
// that had a newer version (floor) keeps it.
func Lay(files map[string]string, floor int64) (l Laid) {
	f := ParseFoundation(files[manifestPath])
	switch {
	case f.Invalid:
		return l
	case !f.On:
		lock, ok := files[lockPath]
		if !ok {
			return l
		}
		owned := []string{lockPath}
		if m, err := manifest(lock); err == nil {
			list, _ := get(m, "files").(pyjson.Obj)
			for _, kv := range list {
				owned = append(owned, kv.K)
			}
		}
		slices.Sort(owned)
		for _, p := range slices.Compact(owned) {
			if _, ok := files[p]; ok {
				l.Changes = append(l.Changes, Change{Path: p, Delete: true})
			}
		}
		l.Notes = []string{`The foundation was taken out because kaisen.json no longer has a "foundation" key.`}
		return l
	}
	set := func(p, text string) bool {
		if have, ok := files[p]; ok && have == text {
			return false
		}
		l.Changes = append(l.Changes, Change{Path: p, Text: text})
		return true
	}
	if asked, _ := number(f.Version); float64(floor) > asked && floor == library.version {
		m, _ := manifest(files[manifestPath])
		part, _ := get(m, "foundation").(pyjson.Obj)
		m = with(m, "foundation", with(part, "version", floor))
		set(manifestPath, indented(m)+"\n")
		f.Version = floor
		l.Notes = append(l.Notes, fmt.Sprintf("kaisen.json asked for an older foundation than this build had; it was raised to version %d.", floor))
	}
	var clashing, shadowing, dropped []string
	for _, p := range slices.Sorted(maps.Keys(files)) {
		switch {
		case ofLibrary(p) || p == lockPath:
		case OfFoundation(p):
			clashing = append(clashing, p)
		case shadowProblem(p) != "":
			shadowing = append(shadowing, p)
		}
	}
	for _, p := range slices.Concat(clashing, shadowing) {
		l.Changes = append(l.Changes, Change{Path: p, Delete: true})
	}
	reqs, listed := files[required]
	stripped := reqs
	if listed {
		var keep []string
		for _, line := range bareLines(reqs) {
			if hostile(line) {
				dropped = append(dropped, clean(line))
			} else {
				keep = append(keep, line)
			}
		}
		if stripped = strings.Join(keep, "\n"); keep != nil {
			stripped += "\n"
		}
	}
	// Python compares the whole text, so one that only ends or breaks its lines in another way is written again too.
	rewritten := stripped != reqs
	l.Keep = clashing != nil || shadowing != nil || rewritten
	changed := false
	for _, x := range library.files {
		changed = set(x.K, x.V.(string)) || changed
	}
	changed = set(lockPath, lockText(f.Version)) || changed
	if add := lacking(stripped); add != nil {
		text := strings.TrimRight(stripped, "\n")
		if text != "" {
			text += "\n"
		}
		stripped = text + strings.Join(add, "\n") + "\n"
		changed = true
		l.Notes = append(l.Notes, "requirements.txt now lists the foundation's pinned dependencies.")
	}
	if stripped != reqs {
		set(required, stripped)
	}
	if clashing != nil {
		l.Notes = append(l.Notes, "These files clashed with the foundation and were removed (a restore point was taken first): "+strings.Join(clashing, ", "))
	}
	if shadowing != nil {
		l.Notes = append(l.Notes, "These files were removed because their names would replace a module the app imports (a restore point "+
			"was taken first; pick another name): "+strings.Join(shadowing, ", "))
	}
	if dropped != nil {
		l.Notes = append(l.Notes, "These requirements.txt lines were removed (index URLs, find-links, editable installs and git or URL "+
			"sources are not allowed with the foundation; use a pinned name==version): "+strings.Join(dropped, "; "))
	}
	if changed || shadowing != nil || dropped != nil {
		l.Notes = slices.Insert(l.Notes, 0, "The platform wrote the app foundation into foundation/ (read foundation/README.md before using it).")
	}
	return l
}

func with(o pyjson.Obj, k string, v any) pyjson.Obj {
	o = slices.Clone(o)
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, pyjson.KV{K: k, V: v})
}

// LaidVersion is the library's version according to a build's lock file, or 0.
func LaidVersion(lock string) int64 {
	m, err := manifest(lock)
	if err != nil {
		return 0
	}
	n, _ := get(m, "version").(int64)
	return n
}

// Notice tells people who take a build elsewhere what the platform did for it.
func Notice(slug string) string {
	return "# Running " + slug + " outside PicoPaaS\n\n" +
		"This app uses the PicoPaaS app foundation (foundation/). Before the first start, set:\n\n" +
		"- `FOUNDATION_ADMIN_PASSWORD`: at least 16 characters; creates the first account `admin` (it must change the " +
		"password at its first sign-in).\n" +
		"- `FOUNDATION_TRUSTED_PROXIES`: how many reverse proxies sit in front of the app (default 0; `1` behind one proxy).\n" +
		"- a database through `DATABASE_URL`, or `DB_*` variables.\n\n" +
		"The platform's own test account and its password are not part of this export; without " +
		"`KAISEN_FOUNDATION_TEST_PASSWORD` the account does not exist. Read foundation/README.md for the rest.\n"
}
