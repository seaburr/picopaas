package kaisen

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// told is what a Python function returned, or the message of what it raised.
type told[T any] struct {
	OK    T
	Error string
}

type oldRun struct {
	Kind, Status      string
	Messages, Review  JSON
	Summary, Error    *string
	Cost              float64
	Created, Finished string
}

type runSetup struct {
	Brief, Said  string
	PlanFirst    bool `json:"plan_first"`
	Forked, Last bool
	Plan         *string
	Files        [][2]any
}

type runWant struct {
	View          JSON
	Resets, Steps int
	Progress      *struct {
		Step     *int
		LastTool JSON `json:"last_tool"`
	}
	Pending          bool
	Request          *string
	Review, Packages JSON
	Texts            []string
}

type golden struct {
	Diffs        [][3]json.RawMessage
	Fingerprints [][2]json.RawMessage
	Blobs        [][3]any
	Repos        [][2]string
	Domains      [][2]json.RawMessage
	Names        [][2]json.RawMessage
	Values       [][2]json.RawMessage
	Outputs      [][5]json.RawMessage
	Runs         [][3]json.RawMessage
	Talks        []string
	Slugs        [][2]string
	Missing      [][3]json.RawMessage
	Notes        [][2]json.RawMessage
	Transcripts  [][2]json.RawMessage
	Rounded      [][3]float64
}

func (j *JSON) UnmarshalJSON(b []byte) error { return j.Scan(b) }

func load(t testing.TB, raw []byte, into any) {
	t.Helper()
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("%.200s: %v", raw, err)
	}
}

func readRuns(t testing.TB) (g golden) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/kaisen_runs.json")
	if err != nil {
		t.Fatal(err)
	}
	load(t, raw, &g)
	return g
}

// short is how the golden file keeps a long text.
func short(s string) string {
	if len([]rune(s)) < 300 {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func asJSON(t testing.TB, v any) string {
	t.Helper()
	b, err := pyjson.Marshal(v, pyjson.Default)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func message(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestDiffsMatchPython(t *testing.T) {
	hide := NewMask("not-the-password")
	changed := 0
	for i, c := range readRuns(t).Diffs {
		var old, now map[string]string
		var want struct {
			Added, Removed []string
			Changed        []Changed
			Truncated      bool
		}
		load(t, c[0], &old)
		load(t, c[1], &now)
		load(t, c[2], &want)
		got := Compare(old, now, hide)
		for i, f := range got.Changed {
			got.Changed[i].Diff = short(f.Diff)
			changed++
		}
		if !reflect.DeepEqual(got, Diff{want.Added, want.Removed, want.Changed, want.Truncated}) {
			t.Fatalf("case %d: %q to %q:\n%+v\nwant\n%+v", i, old, now, got, want)
		}
	}
	if changed < 200 {
		t.Errorf("only %d files changed", changed)
	}
}

func TestBigDiffsStop(t *testing.T) {
	old, now := map[string]string{}, map[string]string{}
	for _, p := range strings.Split("abcdefghijklmnopq", "") {
		old[p], now[p] = strings.Repeat("é\n", 4000), strings.Repeat("è\n", 4000)
	}
	d := Compare(old, now, NewMask())
	total := 0
	for _, f := range d.Changed {
		total += len(f.Diff)
		if f.Diff != "" && !strings.HasSuffix(f.Diff, "\n... diff truncated\n") || len(f.Diff) > diffFile+40 || strings.ToValidUTF8(f.Diff, "") != f.Diff {
			t.Errorf("%s: %d bytes, ending in %q", f.Path, len(f.Diff), f.Diff[max(0, len(f.Diff)-40):])
		}
	}
	if !d.Truncated || len(d.Changed) != 17 || d.Changed[16].Diff != "" || total > diffAll+diffFile+40 {
		t.Errorf("%d files, %d bytes, truncated %v", len(d.Changed), total, d.Truncated)
	}
}

func TestRestorePointsMatchPython(t *testing.T) {
	g := readRuns(t)
	for _, c := range g.Fingerprints {
		var files map[string]string
		var want string
		load(t, c[0], &files)
		load(t, c[1], &want)
		if got := Fingerprint(files); got != want {
			t.Errorf("%q: %s, want %s", files, got, want)
		}
		if back, err := Unpack(Pack(files)); len(files) > 0 && (err != nil && !strings.Contains(string(c[0]), "\\ud83d") || err == nil && !reflect.DeepEqual(back, files)) {
			t.Errorf("%q came back as %q, %v", files, back, err)
		}
	}
	for i, c := range g.Blobs {
		blob, err := hex.DecodeString(c[0].(string))
		if err != nil {
			t.Fatal(err)
		}
		files, err := Unpack(blob)
		if (err == nil) != c[1].(bool) || len(files) != int(c[2].(float64)) || err != nil && !errors.Is(err, ErrDamaged) {
			t.Errorf("blob %d: %d files, %v; want %v", i, len(files), err, c[1:])
		}
	}
}

func TestSettingsRulesMatchPython(t *testing.T) {
	g := readRuns(t)
	for _, c := range g.Repos {
		if got := Repo(c[0]); got != c[1] {
			t.Errorf("repository %q: %q, want %q", c[0], got, c[1])
		}
	}
	for _, c := range g.Domains {
		var in []string
		var want told[[]string]
		load(t, c[0], &in)
		load(t, c[1], &want)
		if got, err := Domains(in); !slices.Equal(got, want.OK) || message(err) != want.Error {
			t.Errorf("domains %q: %q %v, want %+v", in, got, err, want)
		}
	}
	for i, list := range [][][2]json.RawMessage{g.Names, g.Values} {
		for _, c := range list {
			var in string
			var want told[any]
			load(t, c[0], &in)
			load(t, c[1], &want)
			name, value := in, "long enough"
			if i == 1 {
				name, value = "A", in
			}
			if err := CheckSecret(name, value); message(err) != want.Error {
				t.Errorf("%q: %v, want %q", in, err, want.Error)
			}
		}
	}
}

func TestOutputsMatchPython(t *testing.T) {
	box, err := fernet.New("MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTIzNDU2Nzg5MDE=")
	if err != nil {
		t.Fatal(err)
	}
	refused := map[string]bool{}
	for _, c := range readRuns(t).Outputs {
		var was struct {
			Mode     string `json:"output_mode"`
			Repo     string `json:"github_repo"`
			Branch   string `json:"github_branch"`
			Auth     string `json:"github_auth"`
			PushDone bool   `json:"push_on_finish"`
			OpenPR   bool   `json:"open_pr"`
		}
		var project string
		var sent struct {
			Mode, Repo, Branch, Auth *string
			Token                    *string `json:"github_token"`
			PushDone                 *bool   `json:"push_on_finish"`
			OpenPR                   *bool   `json:"open_pr"`
			Clear                    bool    `json:"clear_github_token"`
		}
		var problem *string
		var want []any
		for i, into := range []any{&was, &project, &sent, &problem, &want} {
			load(t, c[i], into)
		}
		o := Output{Mode: was.Mode, Repo: was.Repo, Branch: was.Branch, Auth: was.Auth, PushDone: was.PushDone, OpenPR: was.OpenPR}
		if o.Auth == "build" {
			if o.Token, err = seal(box, "the-old-token"); err != nil {
				t.Fatal(err)
			}
		}
		err := o.Set(OutputChange{Mode: sent.Mode, Repo: sent.Repo, Branch: sent.Branch, Auth: sent.Auth, Token: sent.Token, PushDone: sent.PushDone, OpenPR: sent.OpenPR, ClearToken: sent.Clear}, project != "", box)
		told := ""
		if problem != nil {
			told = *problem
			refused[told] = true
		}
		if got := []any{o.Mode, o.Repo, o.Branch, o.Auth, o.PushDone, o.OpenPR, reveal(box, o.Token)}; message(err) != told || !reflect.DeepEqual(got, want) {
			t.Errorf("%s with %s:\n%v %v, want\n%v %q", c[0], c[2], got, err, want, told)
		}
	}
	if len(refused) != 8 {
		t.Errorf("only these rules were tried: %v", refused)
	}
}

func (o oldRun) run(t testing.TB) *Run {
	t.Helper()
	text := func(s *string) sql.NullString {
		if s == nil {
			return sql.NullString{}
		}
		return sql.NullString{String: *s, Valid: true}
	}
	at := func(s string) store.Time {
		if s == "" {
			return store.Time{}
		}
		v, err := time.Parse("2006-01-02T15:04:05", s)
		if err != nil {
			t.Fatal(err)
		}
		return store.At(v)
	}
	list, _ := o.Messages.V.([]any)
	return &Run{Kind: o.Kind, Status: o.Status, Messages: list, Review: o.Review, Summary: text(o.Summary), Error: text(o.Error), Cost: o.Cost, CreatedAt: at(o.Created), FinishedAt: at(o.Finished)}
}

func TestRunsMatchPython(t *testing.T) {
	g := readRuns(t)
	hide := NewMask("not-the-password")
	var runs []*Run
	var briefs []string
	pending, asked := 0, 0
	for i, c := range g.Runs {
		var old oldRun
		var setup runSetup
		var want runWant
		load(t, c[0], &old)
		load(t, c[1], &setup)
		load(t, c[2], &want)
		r := old.run(t)
		runs, briefs = append(runs, r), append(briefs, setup.Brief)
		b := &Build{Name: "Tea & <b>", Brief: setup.Brief, PlanFirst: setup.PlanFirst, ForkedFrom: sql.NullInt64{Int64: 1, Valid: setup.Forked}}
		same := func(what string, got, want any) {
			t.Helper()
			if a, b := asJSON(t, got), asJSON(t, want); a != b {
				t.Errorf("run %d, %s: %s, want %s\nof %s", i, what, a, b, c[0])
			}
		}
		same("view", r.Messages.View(), want.View.V)
		same("resets", r.Messages.Resets(), want.Resets)
		same("steps", r.Messages.Steps(), want.Steps)
		if want.Progress != nil {
			step, tool := r.Messages.Progress()
			same("progress", []any{step, tool}, []any{pointed(want.Progress.Step), want.Progress.LastTool.V})
		}
		same("plan pending", PlanPending(b, r), want.Pending)
		same("request", pointed(r.Request()), pointed(want.Request))
		same("review", r.ReviewView(hide), want.Review.V)
		same("packages", r.PackagesView(hide), want.Packages.V)
		if want.Pending {
			pending++
		}
		if want.Request != nil {
			asked++
		}

		var files []*Listed
		for _, f := range setup.Files {
			files = append(files, &Listed{f[0].(string), int64(f[1].(float64))})
		}
		last := r
		if !setup.Last {
			last = nil
		}
		for preview, address := range []string{"", "https://x.example"} { // Python had one of them
			text := short(Text(get(Feedback(b, files, last, setup.Said, address, "+notes"), "content")))
			if text == want.Texts[1] {
				break
			} else if preview == 1 {
				t.Errorf("run %d, feedback: %s, want %s", i, text, want.Texts[1])
			}
		}
		for n, m := range map[int]pyjson.Obj{0: Seed(b, "+notes", b.PlanFirst), 2: Question(b, files, last, setup.Said), 3: Continue(b, files, setup.Plan, r.Messages, "auto", "+notes")} {
			if text := short(Text(get(m, "content"))); text != want.Texts[n] {
				t.Errorf("run %d, text %d: %s, want %s\nof %s", i, n, text, want.Texts[n], c[0])
			}
		}
	}
	if pending < 5 || asked < 10 {
		t.Errorf("%d plans wait and %d runs have a request", pending, asked)
	}
	for i, want := range g.Talks {
		if got := short(Conversation("Tea", briefs[i*4], runs[i*4:i*4+4], hide)); got != want {
			t.Errorf("conversation %d: %s, want %s", i, got, want)
		}
	}
}

func pointed[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestSmallRulesMatchPython(t *testing.T) {
	g := readRuns(t)
	for _, c := range g.Slugs {
		if got := Slug(c[0]); got != c[1] {
			t.Errorf("slug of %q: %q, want %q", c[0], got, c[1])
		}
	}
	for _, c := range g.Missing {
		var files map[string]string
		var have, want []string
		load(t, c[0], &files)
		load(t, c[1], &have)
		load(t, c[2], &want)
		var all []*Asset
		for _, p := range have {
			all = append(all, &Asset{Kind: "asset", Path: p})
		}
		if got := Missing(files, all); !slices.Equal(got, want) {
			t.Errorf("missing from %q with %q: %q, want %q", files, have, got, want)
		}
	}
	for _, c := range g.Notes {
		var rows []struct {
			Kind, Path, Ext string
			Size            int64
			Width, Height   int64
			Description     string
			Run             *int64 `json:"run_id"`
		}
		var want string
		load(t, c[0], &rows)
		load(t, c[1], &want)
		var all []*Asset
		for _, r := range rows {
			all = append(all, &Asset{Kind: r.Kind, Path: r.Path, Ext: r.Ext, Size: r.Size, Width: sql.NullInt64{Int64: r.Width, Valid: true}, Height: sql.NullInt64{Int64: r.Height, Valid: true}, Description: r.Description, RunID: sql.NullInt64{Valid: r.Run != nil}})
		}
		if got := uploadsNote(all); got != want {
			t.Errorf("note on %s: %q, want %q", c[0], got, want)
		}
	}
	hide := NewMask("not-the-password")
	for _, c := range g.Transcripts {
		var in JSON
		var want [][2]string
		load(t, c[0], &in)
		load(t, c[1], &want)
		list, _ := in.V.([]any)
		got := [][2]string{}
		for _, l := range hide.Transcript(list) {
			got = append(got, [2]string{l.Role, l.Text})
		}
		if !slices.Equal(got, want) {
			t.Errorf("transcript of %s:\n%q, want\n%q", c[0], got, want)
		}
	}
	for _, c := range g.Rounded {
		if got := Round(c[0], int(c[1])); got != c[2] {
			t.Errorf("round(%v, %v) = %v, want %v", c[0], c[1], got, c[2])
		}
	}
}
