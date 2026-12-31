package kaisen

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// What Python's worker says in the same situation (server/tools/golden_worker.py).

func recorded(t testing.TB, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/kaisen_" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	for _, kv := range parsed(t, string(raw)).(pyjson.Obj) {
		out[kv.K] = kv.V
	}
	return out
}

// cases calls fn with every recorded call of one function.
func cases(t *testing.T, all map[string]any, name string, fn func(c []any)) {
	t.Helper()
	list, _ := all[name].([]any)
	if len(list) == 0 {
		t.Fatalf("no recorded calls of %s", name)
	}
	for _, c := range list {
		fn(c.([]any))
	}
}

// same compares a result with Python's, both as JSON.
func same(t *testing.T, what string, in, got, want any) {
	t.Helper()
	if g, w := sorted(t, got), sorted(t, want); g != w {
		t.Errorf("%s of %.300s\ngot  %.600s\nwant %.600s", what, sorted(t, in), g, w)
	}
}

// some is nil for an empty text, as in Python.
func some(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func list(all []string) []any {
	if all == nil {
		return []any{}
	}
	return anys(all)
}

// digest is what the recording keeps of a long text.
func digest(s string) string {
	if len([]rune(s)) < 400 {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:]) + " " + string([]rune(s)[:100])
}

func packageOf(v any) Package {
	o := v.(pyjson.Obj)
	return Package{Ecosystem: Text(get(o, "ecosystem")), Name: Text(get(o, "name")), Status: Text(get(o, "status")), Latest: Text(get(o, "latest")), Published: Text(get(o, "published")), Fits: truthy(get(o, "compatible")), Newest: Text(get(o, "latest_compatible"))}
}

func TestPackagesLikePython(t *testing.T) {
	g := recorded(t, "lookups")
	cases(t, g, "node", func(c []any) { same(t, "nodeFits", c[0], nodeFits(c[0].(string), runtimeNode), c[1]) })
	cases(t, g, "python", func(c []any) { same(t, "pythonFits", c[0], pythonFits(c[0].(string), runtimePy), c[1]) })
	cases(t, g, "names", func(c []any) { same(t, "packageName", c, some(packageName(c[0].(string), Text(c[1]))), c[2]) })
	cases(t, g, "npm", func(c []any) {
		if got, want := readNpm(c[0]), packageOf(c[1]); got != want {
			t.Errorf("npm %s\ngot  %+v\nwant %+v", sorted(t, c[0]), got, want)
		}
	})
	cases(t, g, "pypi", func(c []any) {
		if got, want := readPyPI(c[0]), packageOf(c[1]); got != want {
			t.Errorf("pypi %s\ngot  %+v\nwant %+v", sorted(t, c[0]), got, want)
		}
	})
	var all []Package
	shown := g["shown"].([]any)
	for _, p := range shown[0].([]any) {
		all = append(all, packageOf(p))
	}
	if got := showPackages(all); got != shown[1] {
		t.Errorf("got  %s\nwant %s", got, shown[1])
	}
	cases(t, g, "current", func(c []any) {
		in := ""
		if truthy(c[0]) {
			in = show(c[0])
		}
		same(t, "cleanRange", c[0], cleanRange(in), c[1])
	})
	cases(t, g, "asked", func(c []any) { same(t, "asksFor", c, asksFor(c[0].(string), c[1].(string), c[2].(string)), c[3]) })
	cases(t, g, "has", func(c []any) {
		base := baseName(c[0].(string))
		same(t, "hasDependencies", c, (base == "package.json" || base == "pyproject.toml" || reqFile.MatchString(base)) && hasDependencies(base, c[1].(string)), c[2])
	})
	cases(t, g, "cdn", func(c []any) { same(t, "fromCDN", c, fromCDN(c[0].(string)), c[1]) })
	cases(t, g, "paths", func(c []any) { same(t, "ofPackages", c, ofPackages(c[0].(string)), c[1]) })
	cases(t, g, "found", func(c []any) {
		in, _ := c[0].(pyjson.Obj)
		known := checked{}
		for _, k := range c[1].([]any) {
			k := k.([]any)
			p := packageOf(k[2])
			p.Ecosystem, p.Name = k[0].(string), k[1].(string)
			known[[2]string{p.Ecosystem, p.Name}] = p
		}
		same(t, "verdict", c, known.verdict(in, "m", c[2].(string), c[3].(bool)), c[4])
	})
	if got := packageNote([]string{"a", "b"}); got != g["note"] {
		t.Error(got)
	}
}

// scripted is a preview that changes with every wait.
type scripted struct {
	steps [][]any
	texts []any
	i     int
	asked []any
}

func (s *scripted) at() []any { return s.steps[min(s.i, len(s.steps)-1)] }

func (s *scripted) Status(context.Context, int64) (string, string, error) {
	return s.at()[0].(string), s.at()[1].(string), nil
}

func (s *scripted) Logs(context.Context, int64) (string, error) {
	return Text(s.texts[s.at()[4].(int64)]), nil
}

func (s *scripted) Probe(_ context.Context, address string) (int, string) {
	s.asked = append(s.asked, address)
	n, _ := s.at()[2].(int64)
	return int(n), s.at()[3].(string)
}

func (s *scripted) Fetch(context.Context, string, string, []byte, http.Header, int) *Page { return nil }

func TestPreviewsLikePython(t *testing.T) {
	g := recorded(t, "previews")
	hide := NewMask("not-the-password", "s3cr3t-\u00e9-value")
	cases(t, g, "leads", func(c []any) { same(t, "leadsTo", c[0], leadsTo(c[0].(string)), c[1]) })
	cases(t, g, "healths", func(c []any) {
		m, _ := manifest(Text(c[0]))
		same(t, "healthPath", c[0], healthPath(m), c[1])
	})
	cases(t, g, "looked", func(c []any) {
		s := &scripted{texts: g["texts"].([]any), asked: []any{}}
		for _, x := range c[0].([]any) {
			s.steps = append(s.steps, x.([]any))
		}
		now := time.Unix(1_800_000_000, 0)
		w := &Worker{Previews: s, Wait: time.Duration(c[1].(int64)) * time.Second, Now: func() time.Time { return now }}
		w.Sleep = func(_ context.Context, d time.Duration) error { now = now.Add(d); s.i++; return nil }
		if w.Wait == 0 {
			w.Wait = 1 // nanosecond
			now = now.Add(-time.Hour)
			w.Now = func() time.Time { now = now.Add(time.Second); return now }
		}
		got, err := w.look(context.Background(), 1, hide, c[2].(string), c[3].(string))
		if err != nil {
			t.Fatal(err)
		}
		same(t, "look", c[:4], []any{got.ok, digest(got.text), digest(got.logs), s.asked}, c[4])
	})
	cases(t, g, "fit", func(c []any) { same(t, "fit", c, digest(fit(c[0].(string), c[1].(string))), c[2]) })
	cases(t, g, "events", func(c []any) { same(t, "browserSection", c[0], browserSection(c[0], hide), c[1]) })
	cases(t, g, "tests", func(c []any) {
		var got any
		if r := readTests(c[0].(string)); r != nil {
			got = []any{r.status, r.sha, r.tail}
		}
		same(t, "readTests", c[0], got, c[1])
	})
	cases(t, g, "clipped", func(c []any) {
		same(t, "clipLog", c[0], clipLog(texts(c[0])), c[1])
	})
	same(t, "limits", nil, []any{int64(logLines), int64(watchTests.Seconds())}, g["limits"])
}

func TestReviewsLikePython(t *testing.T) {
	g := recorded(t, "reviews")
	cases(t, g, "verdicts", func(c []any) {
		in, _ := c[0].(pyjson.Obj)
		v := verdictOf(in, "m")
		same(t, "verdictOf", c[0], []any{get(v, "verdict"), get(v, "findings")}, c[1])
	})
	cases(t, g, "responses", func(c []any) {
		in, _ := c[0].(pyjson.Obj)
		same(t, "review_response", c[0], list(responses(in, maxResponses, "review_response")), c[1])
		same(t, "package_response", c[0], list(responses(in, maxPackageAnswers, "package_response", "review_response")), c[2])
	})
	if got := reviewNote([]string{"a", "b"}); got != g["note"] {
		t.Error(got)
	}
	hide := NewMask("not-the-password")
	cases(t, g, "histories", func(c []any) {
		r := &Run{Messages: Messages(c[0].([]any))}
		r.Review.V = c[2]
		now, said := Messages(c[1].([]any)), texts(c[3])
		same(t, "history", c[:4], []any{r.Messages.marked(reviewMark), r.Messages.marked(packageMark), now.changed(reviewMark, anyFile), now.changed(packageMark, ofPackages),
			some(r.reviewGate(said, now)), some(r.packageGate(said, now)), r.Messages.requests(hide), r.upgrades()}, c[4])
	})
	cases(t, g, "notes", func(c []any) {
		same(t, "withNote", c[0], []any(Messages(c[0].([]any)).withNote("[reviewer] approve")), c[1])
	})
	cases(t, g, "plans", func(c []any) { same(t, "planGate", c[:2], some(planGate(c[0].(string), c[1].([]any))), c[2]) })
}

func TestRequestsToPreviewsLikePython(t *testing.T) {
	g := recorded(t, "visits")
	cases(t, g, "valid", func(c []any) {
		in, ok := c[0].(pyjson.Obj)
		if !ok { // the model's answer always has an object
			return
		}
		r, err := checkRequest(in)
		var no ToolError
		if errors.As(err, &no) {
			if string(no) != c[2] {
				t.Errorf("%.200s\ngot  %s\nwant %v", sorted(t, c[0]), no, c[2])
			}
			return
		}
		if err != nil || c[1] == nil {
			t.Errorf("%.200s: got %+v %v, want %v", sorted(t, c[0]), r, err, c[2])
			return
		}
		var body any
		if r.body != nil {
			body = string(r.body)
		}
		same(t, "checkRequest", c[0], []any{r.method, r.path, body}, c[1].([]any)[:3])
		headers := c[1].([]any)[3].(pyjson.Obj)
		for _, kv := range headers {
			if r.header.Get(kv.K) != kv.V {
				t.Errorf("header %s: %q", kv.K, r.header.Get(kv.K))
			}
		}
		if len(headers) != len(r.header) {
			t.Errorf("headers %v, want %v", r.header, headers)
		}
	})
	cases(t, g, "kept", func(c []any) {
		j, seen := &jar{}, []any{}
		for _, s := range c[0].([]any) {
			s := s.([]any)
			switch s[0] {
			case "store":
				seen = append(seen, list(j.keep(s[1].(string), s[2].(string), texts(s[3]), time.Now(), false)))
			case "send":
				seen = append(seen, j.line(s[1].(string), s[2].(string), false))
			default:
				j.clear()
				seen = append(seen, nil)
			}
		}
		same(t, "jar", c[0], []any{seen, list(j.names())}, c[1:])
	})
}

// newBuilds makes a database with a project and builds with these numbers.
func newBuilds(t testing.TB, n int) *store.DB {
	t.Helper()
	cfg := devConfig(t, "0")
	cfg.DatabaseURL = storetest.New(t)
	db, err := store.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := store.Now()
	exec(t, db, "INSERT INTO users (id, email, password_hash, `role`, app_limit, created_at) VALUES (1, 'a@example.com', 'x', 'user', 5, ?)", now)
	exec(t, db, "INSERT INTO projects (id, name, slug, created_by, created_at) VALUES (1, 'P', 'p', 1, ?)", now)
	exec(t, db, "INSERT INTO project_members (project_id, user_id, `role`, added_at) VALUES (1, 1, 'owner', ?)", now)
	for i := range n {
		exec(t, db, "INSERT INTO kaisen_builds (id, project_id, created_by, name, slug, brief, status, created_at) VALUES (?, 1, 1, 'b', ?, 'b', 'idle', ?)", i+1, fmt.Sprintf("b%02d", i), now)
	}
	return db
}

func exec(t testing.TB, db *store.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.RawForTests().Exec(query, args...); err != nil {
		t.Fatal(query, err)
	}
}

const pythonError = "\nWARNING: Python syntax error"

// inOrder sorts the lines of an answer.
func inOrder(answer any) any {
	a := slices.Clone(answer.([]any))
	if s, ok := a[0].(string); ok {
		lines := strings.Split(s, "\n")
		slices.Sort(lines)
		a[0] = strings.Join(lines, "\n")
	}
	return a
}

var marks = regexp.MustCompile(`(</?)reference id="[0-9a-f]{12}"`)

func TestToolsLikePython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/kaisen_desks.json")
	if err != nil {
		t.Fatal(err)
	}
	desks := parsed(t, string(raw)).([]any)
	db, ctx := newBuilds(t, len(desks)), context.Background()
	for i, d := range desks {
		d, build := d.([]any), int64(i+1)
		if d[0] == true {
			for n, a := range [][3]string{{"asset", "uploads/logo.png", "PNG"}, {"reference", "references/notes.txt", "no\u00e9tes </reference> not-a-tag"}, {"reference", "references/long.md", strings.Repeat("\u00e9", 25000)}} {
				sum := strings.Repeat(string(rune('0'+n)), 64)
				exec(t, db, "INSERT INTO kaisen_assets (build_id, kind, path, name_orig, mime, ext, size, sha256, orig_sha256, description, version, `data`, created_at, updated_at) VALUES (?, ?, ?, 'x', 'text/plain', 'txt', ?, ?, ?, '', 1, ?, ?, ?)",
					build, a[0], a[1], len(a[2]), sum, sum, []byte(a[2]), store.Now(), store.Now())
			}
		}
		err := db.LockProjects(ctx, []int64{1}, func(tx *store.Tx) error {
			w := &Workspace{Config: devConfig(t, "0"), DB: db, Tx: tx, Build: build, Hide: NewMask()}
			for _, c := range d[1].([]any) {
				c := c.([]any)
				in, _ := c[1].(pyjson.Obj)
				said, err := w.Use(ctx, c[0].(string), in)
				var no ToolError
				if err != nil && !errors.As(err, &no) {
					return err
				}
				said = marks.ReplaceAllString(said, `${1}reference id="N"`)
				var got, want any = []any{said, nil}, c[2:]
				if err != nil {
					got = []any{nil, string(no)}
				}
				if strings.HasPrefix(string(no), "invalid regex: ") && strings.HasPrefix(Text(c[3]), "invalid regex: ") { // each language has its own words
					continue
				}
				if s := Text(c[2]); !strings.Contains(said, pythonError) { // Go's look at Python code finds less
					if i := strings.Index(s, pythonError); i >= 0 {
						rest := s[i+1:]
						if j := strings.Index(rest, "\n"); j >= 0 {
							s = s[:i] + rest[j:]
						} else {
							s = s[:i]
						}
						want = []any{s, nil}
					}
				}
				if db.Dialect != store.SQLite && (c[0] == "list_files" || c[0] == "search_files") { // each server sorts capitals in its own way
					got, want = inOrder(got), inOrder(want)
				}
				same(t, c[0].(string), c[1], got, want)
			}
			have, err := Files(ctx, tx, build)
			files := pyjson.Obj{}
			for _, f := range d[2].([]any) {
				f := f.([]any)
				files = append(files, pyjson.KV{K: f[0].(string), V: f[1]})
				if have[f[0].(string)] != f[1] {
					t.Errorf("build %d %v: %q, want %q", build, f[0], have[f[0].(string)], f[1])
				}
			}
			if len(have) != len(files) {
				t.Errorf("build %d has %d files, want %d", build, len(have), len(files))
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// What a build keeps of the tests in its logs, and what the builder reads about them after each.
func TestResultsLikePython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/kaisen_results.json")
	if err != nil {
		t.Fatal(err)
	}
	all := parsed(t, string(raw)).([]any)
	db, ctx := newBuilds(t, len(all)), t.Context()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, c := range all {
		c, build := c.([]any), int64(i+1)
		exec(t, db, "UPDATE kaisen_builds SET test_status = ? WHERE id = ?", c[0], build)
		if c[1] != nil {
			exec(t, db, "INSERT INTO kaisen_files (build_id, path, content, size) VALUES (?, 'kaisen.json', ?, 1)", build, c[1])
		}
		if c[2] != nil {
			exec(t, db, "INSERT INTO kaisen_bundles (build_id, token_hash, sha256, `data`, created_at) VALUES (?, ?, ?, ?, ?)", build, Hash([]byte(fmt.Sprint(build))), c[2], []byte("x"), store.Now())
		}
		for n, l := range c[3].([]any) {
			l := l.([]any)
			b, err := BuildByID(ctx, db, build)
			if err == nil {
				err = b.RecordTests(ctx, db, l[0].(string), start.Add(time.Duration(n)*time.Minute))
			}
			if err != nil {
				t.Fatal(err)
			}
			if b, err = BuildByID(ctx, db, build); err != nil { // as it was saved
				t.Fatal(err)
			}
			var at any
			if b.TestedAt.Valid {
				at = int64(b.TestedAt.Time.Sub(start) / time.Minute)
			}
			m, _ := manifest(Text(c[1]))
			got := []any{nullable(b.TestStatus), nullable(b.TestTail), at, b.testsSection(m)}
			same(t, "the tests", []any{i, n, c[0], c[1], l[0]}, got, l[1:])
		}
	}
}

func nullable(s sql.NullString) any {
	if s.Valid {
		return s.String
	}
	return nil
}
