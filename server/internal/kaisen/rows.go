package kaisen

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// What builds read and write.

const (
	// MaxBrief, MaxMessage and MaxName are in characters. A message is a change request, a question or an answer.
	MaxBrief   = 8000
	MaxMessage = 4000
	MaxName    = 60

	// SnapshotsKept is how many restore points a build has.
	SnapshotsKept = 5
	// MaxUploads counts files, of both kinds. The images of a build and what only the model reads have their own sizes.
	MaxUploads        = 20
	MaxImageBytes     = 6 << 20
	MaxReferenceBytes = 1 << 20
)

// Builds lists the builds that match a condition.
func Builds(ctx context.Context, q store.Q, projects []int64) ([]*Build, error) {
	in, args := store.In(projects)
	return store.List(ctx, q, (*Build).fields, store.SQL("SELECT ")+buildCols+" FROM kaisen_builds WHERE deleted_at IS NULL AND project_id IN "+in+" ORDER BY id DESC", args...)
}

const buildCols = "id, project_id, created_by, name, slug, brief, app_id, status, created_at, deleted_at, output_mode, github_repo, github_branch, push_on_finish, open_pr, " +
	"github_auth, github_token_enc, test_status, test_ran_at, test_tail, forked_from_id, forked_from_snapshot_id, plan_first, browser_errors, used_web, " +
	"instructions, instructions_by, instructions_at"

// BuildByID finds a build, a deleted one too, or returns nil.
func BuildByID(ctx context.Context, q store.Q, id int64) (*Build, error) {
	return one(store.List(ctx, q, (*Build).fields, "SELECT "+buildCols+" FROM kaisen_builds WHERE id = ?", id))
}

func one[T any](rows []*T, err error) (*T, error) {
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

const runCols = "id, build_id, status, kind, mode, messages, pending, summary, suggestions, review, error, cost_usd, last_progress_at, hang_retries, attempt, error_reason, started_by, " +
	"created_at, finished_at"

// Runs lists a build's runs, the newest first, and at most n of them; 0 is all.
func Runs(ctx context.Context, q store.Q, build int64, n int) ([]*Run, error) {
	if n == 0 {
		return store.List(ctx, q, (*Run).fields, "SELECT "+runCols+" FROM kaisen_runs WHERE build_id = ? ORDER BY id DESC", build)
	}
	return store.List(ctx, q, (*Run).fields, "SELECT "+runCols+" FROM kaisen_runs WHERE build_id = ? ORDER BY id DESC LIMIT ?", build, n)
}

// RunByID finds a run, or returns nil.
func RunByID(ctx context.Context, q store.Q, id int64) (*Run, error) {
	return one(store.List(ctx, q, (*Run).fields, "SELECT "+runCols+" FROM kaisen_runs WHERE id = ?", id))
}

// LatestRun is the newest run of a build, or nil. working leaves out the runs that only answered a question: there is nothing
// in them to resume.
func LatestRun(ctx context.Context, q store.Q, build int64, working bool) (*Run, error) {
	return one(store.List(ctx, q, (*Run).fields, "SELECT "+runCols+" FROM kaisen_runs WHERE build_id = ? AND (mode <> 'discuss' OR ? = FALSE) ORDER BY id DESC LIMIT 1", build, working))
}

// Files are the texts of a build, by path.
func Files(ctx context.Context, q store.Q, build int64) (map[string]string, error) {
	type row struct{ path, text string }
	rows, err := store.List(ctx, q, func(r *row) []any { return []any{&r.path, &r.text} }, "SELECT path, content FROM kaisen_files WHERE build_id = ?", build)
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.path] = r.text
	}
	return out, err
}

// FileText is one file of a build.
func FileText(ctx context.Context, q store.Q, build int64, path string) (sql.NullString, error) {
	r, err := one(store.List(ctx, q, func(s *sql.NullString) []any { return []any{s} }, "SELECT content FROM kaisen_files WHERE build_id = ? AND path = ?", build, path))
	if r == nil {
		return sql.NullString{}, err
	}
	return *r, err
}

// TextFile is a file of a build.
type TextFile struct {
	Path, Text string
	Size       int64
}

// FileOf finds one file, or returns nil.
func FileOf(ctx context.Context, q store.Q, build int64, path string) (*TextFile, error) {
	return one(store.List(ctx, q, func(f *TextFile) []any { return []any{&f.Path, &f.Text, &f.Size} }, "SELECT path, content, size FROM kaisen_files WHERE build_id = ? AND path = ?", build, path))
}

// FileList is the names and sizes of a build's files, in the database's order.
func FileList(ctx context.Context, q store.Q, build int64) ([]*Listed, error) {
	return store.List(ctx, q, func(f *Listed) []any { return []any{&f.Path, &f.Size} }, "SELECT path, size FROM kaisen_files WHERE build_id = ? ORDER BY path", build)
}

// Write makes changes to a build's files.
func Write(ctx context.Context, db *store.DB, tx *store.Tx, build int64, have map[string]string, changes []Change) error {
	for _, c := range changes {
		_, exists := have[c.Path]
		var err error
		switch {
		case c.Delete:
			_, err = tx.ExecContext(ctx, "DELETE FROM kaisen_files WHERE build_id = ? AND path = ?", build, c.Path)
		case exists:
			_, err = tx.ExecContext(ctx, "UPDATE kaisen_files SET content = ?, size = ? WHERE build_id = ? AND path = ?", c.Text, len(c.Text), build, c.Path)
		default:
			_, err = db.Insert(ctx, tx, "INSERT INTO kaisen_files (build_id, path, content, size) VALUES (?, ?, ?, ?)", build, c.Path, c.Text, len(c.Text))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Fill gives a build that has no files these ones, with the platform's copy of the foundation if they ask for it. floor is the
// version of the foundation that the build had.
func Fill(ctx context.Context, db *store.DB, tx *store.Tx, build int64, files map[string]string, floor int64) error {
	files = Admit(files)
	var changes []Change
	for _, p := range slices.Sorted(maps.Keys(files)) {
		changes = append(changes, Change{Path: p, Text: files[p]})
	}
	if err := Write(ctx, db, tx, build, nil, changes); err != nil {
		return err
	}
	return Lay(files, floor).write(ctx, db, tx, build, files)
}

func (l Laid) write(ctx context.Context, db *store.DB, tx *store.Tx, build int64, files map[string]string) error {
	if l.Keep {
		if _, err := TakeSnapshot(ctx, db, tx, build, "pre_foundation", sql.NullInt64{}); err != nil {
			return err
		}
	}
	return Write(ctx, db, tx, build, files, l.Changes)
}

// Refresh gives a build the platform's own copy of the foundation again, or takes it out, and returns notes about that.
func Refresh(ctx context.Context, db *store.DB, tx *store.Tx, build int64) ([]string, error) {
	files, err := Files(ctx, tx, build)
	if err != nil {
		return nil, err
	}
	l := Lay(files, 0)
	return l.Notes, l.write(ctx, db, tx, build, files)
}

// Snapshot is a restore point without its files.
type Snapshot struct {
	ID, Build int64
	RunID     sql.NullInt64
	Kind      string
	CreatedAt store.Time
	Files     int
	Bytes     int64
	SHA256    string
}

func (s *Snapshot) fields() []any {
	return []any{&s.ID, &s.Build, &s.RunID, &s.Kind, &s.CreatedAt, &s.Files, &s.Bytes, &s.SHA256}
}

// Snapshots lists a build's restore points, the newest first.
func Snapshots(ctx context.Context, q store.Q, build int64) ([]*Snapshot, error) {
	return store.List(ctx, q, (*Snapshot).fields, "SELECT id, build_id, run_id, kind, created_at, files_count, bytes, sha256 FROM kaisen_snapshots WHERE build_id = ? ORDER BY id DESC", build)
}

// SnapshotFiles reads the files of a restore point.
func SnapshotFiles(ctx context.Context, q store.Q, id int64) (map[string]string, error) {
	var blob []byte
	if err := q.QueryRowContext(ctx, "SELECT `blob` FROM kaisen_snapshots WHERE id = ?", id).Scan(&blob); err != nil {
		return nil, err
	}
	return Unpack(blob)
}

// TakeSnapshot keeps a build's files as they are and drops the oldest restore points. It returns 0 when there is nothing to
// keep or it doesn't fit, and the newest restore point's id when nothing has changed since.
func TakeSnapshot(ctx context.Context, db *store.DB, tx *store.Tx, build int64, kind string, run sql.NullInt64) (int64, error) {
	files, err := Files(ctx, tx, build)
	if err != nil || len(files) == 0 {
		return 0, err
	}
	all, err := Snapshots(ctx, tx, build)
	if err != nil {
		return 0, err
	}
	sum := Fingerprint(files)
	if len(all) > 0 && all[0].SHA256 == sum {
		return all[0].ID, nil
	}
	blob := Pack(files)
	if blob == nil {
		return 0, nil
	}
	total := 0
	for _, text := range files {
		total += len(text)
	}
	id, err := db.Insert(ctx, tx, "INSERT INTO kaisen_snapshots (build_id, run_id, kind, created_at, files_count, bytes, sha256, `blob`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		build, run, kind, store.Now(), len(files), total, sum, blob)
	if err == nil && len(all) >= SnapshotsKept {
		_, err = tx.ExecContext(ctx, "DELETE FROM kaisen_snapshots WHERE build_id = ? AND id <= ?", build, all[SnapshotsKept-1].ID)
	}
	return id, err
}

// Secret is a build's secret. The platform's own two aren't among those that lists have.
type Secret struct {
	Name, Value string // Value is still encrypted
	UpdatedAt   store.Time
}

func (s *Secret) fields() []any { return []any{&s.Name, &s.Value, &s.UpdatedAt} }

// Secrets lists the secrets that people gave a build.
func Secrets(ctx context.Context, q store.Q, build int64) ([]*Secret, error) {
	return store.List(ctx, q, (*Secret).fields, "SELECT name, value_enc, updated_at FROM kaisen_secrets WHERE build_id = ? AND name NOT IN (?, ?) ORDER BY name", build, AdminSecret, TestSecret)
}

// OwnSecret is one of the two passwords that the platform made for a build, or nothing.
func OwnSecret(ctx context.Context, q store.Q, box *fernet.Box, build int64, name string) (string, error) {
	s, err := one(store.List(ctx, q, (*Secret).fields, "SELECT name, value_enc, updated_at FROM kaisen_secrets WHERE build_id = ? AND name = ?", build, name))
	if s == nil {
		return "", err
	}
	return reveal(box, sql.NullString{String: s.Value, Valid: true}), nil
}

// MaskFor hides everything secret about each of the builds: the project's keys, the build's own token and all its secrets.
// platform are the server's own keys.
func MaskFor(ctx context.Context, q store.Q, box *fernet.Box, s *Settings, platform []string, builds ...*Build) (map[int64]*Mask, error) {
	ids := make([]int64, len(builds))
	for i, b := range builds {
		ids[i] = b.ID
	}
	in, args := store.In(ids)
	type row struct {
		build int64
		value sql.NullString
	}
	rows, err := store.List(ctx, q, func(r *row) []any { return []any{&r.build, &r.value} }, "SELECT build_id, value_enc FROM kaisen_secrets WHERE build_id IN "+in, args...)
	if err != nil {
		return nil, err
	}
	out := map[int64]*Mask{}
	for _, b := range builds {
		values := slices.Concat(s.Secrets(), []string{reveal(box, b.Output.Token)}, platform)
		for _, r := range rows {
			if r.build == b.ID {
				values = append(values, reveal(box, r.value))
			}
		}
		out[b.ID] = NewMask(values...)
	}
	return out, nil
}

// Item is an entry of a build's inbox: a question for people, or a notice.
type Item struct {
	ID, Build  int64
	RunID      sql.NullInt64
	Kind, Text string
	Answer     sql.NullString
	Status     string
	CreatedAt  store.Time
}

func (i *Item) fields() []any {
	return []any{&i.ID, &i.Build, &i.RunID, &i.Kind, &i.Text, &i.Answer, &i.Status, &i.CreatedAt}
}

const itemCols = "SELECT id, build_id, run_id, kind, text, answer, status, created_at FROM kaisen_inbox "

// Inbox lists the newest entries of a build's inbox.
func Inbox(ctx context.Context, q store.Q, build int64) ([]*Item, error) {
	return store.List(ctx, q, (*Item).fields, itemCols+"WHERE build_id = ? ORDER BY id DESC LIMIT 50", build)
}

// ItemsOf lists all the entries of one kind, the oldest first.
func ItemsOf(ctx context.Context, q store.Q, build int64, kind string) ([]*Item, error) {
	return store.List(ctx, q, (*Item).fields, itemCols+"WHERE build_id = ? AND kind = ? ORDER BY id", build, kind)
}

// ItemByID finds an entry, or returns nil.
func ItemByID(ctx context.Context, q store.Q, id int64) (*Item, error) {
	return one(store.List(ctx, q, (*Item).fields, itemCols+"WHERE id = ?", id))
}

// Tell adds an entry to a build's inbox.
func Tell(ctx context.Context, db *store.DB, q store.Q, build int64, run sql.NullInt64, kind, text, status string) error {
	_, err := db.Insert(ctx, q, "INSERT INTO kaisen_inbox (build_id, run_id, kind, text, status, created_at) VALUES (?, ?, ?, ?, ?, ?)", build, run, kind, text, status, store.Now())
	return err
}

// SpentSince is what a project has spent since then.
func SpentSince(ctx context.Context, q store.Q, project int64, since time.Time) (usd float64, err error) {
	err = q.QueryRowContext(ctx, "SELECT COALESCE(SUM(usd), 0) FROM kaisen_events WHERE project_id = ? AND `at` >= ?", project, store.At(since)).Scan(&usd)
	return usd, err
}

// SpentOn is what a build has cost; member narrows it to one person.
func SpentOn(ctx context.Context, q store.Q, build int64, member sql.NullInt64) (usd float64, err error) {
	err = q.QueryRowContext(ctx, "SELECT COALESCE(SUM(usd), 0) FROM kaisen_events WHERE build_id = ? AND (user_id = ? OR ? = FALSE)", build, member, member.Valid).Scan(&usd)
	return usd, err
}

// Midnight is when today began, UTC.
func Midnight(now time.Time) time.Time { return now.UTC().Truncate(24 * time.Hour) }

// Limit is what a member may spend in a project. NULL is no limit.
type Limit struct {
	User       int64
	Day, Build sql.NullFloat64
}

// Limits are the limits of a project's members, by user.
func Limits(ctx context.Context, q store.Q, project int64) (map[int64]*Limit, error) {
	rows, err := store.List(ctx, q, func(l *Limit) []any { return []any{&l.User, &l.Day, &l.Build} }, "SELECT user_id, cap_day, cap_build FROM kaisen_member_limits WHERE project_id = ?", project)
	out := map[int64]*Limit{}
	for _, l := range rows {
		out[l.User] = l
	}
	return out, err
}

// OverLimit says why a member may not spend more, or nothing. Without a build only the daily limit counts. mine is false in
// messages that somebody else may read.
func OverLimit(ctx context.Context, q store.Q, project, build, user int64, mine bool, now time.Time) (string, error) {
	limits, err := Limits(ctx, q, project)
	l := limits[user]
	if err != nil || l == nil {
		return "", err
	}
	who, by := "Your", "you spent"
	if !mine {
		who, by = "The starter's", "they spent"
	}
	if l.Day.Valid {
		var usd float64
		if err := q.QueryRowContext(ctx, "SELECT COALESCE(SUM(usd), 0) FROM kaisen_events WHERE project_id = ? AND user_id = ? AND `at` >= ?", project, user, store.At(Midnight(now))).Scan(&usd); err != nil {
			return "", err
		}
		if usd >= l.Day.Float64 {
			return fmt.Sprintf("%s member daily limit of $%.2f in this project is reached (%s $%.2f today). "+
				"A project owner can raise it in Kaisen settings; it resets at 00:00 UTC.", who, l.Day.Float64, by, usd), nil
		}
	}
	if build != 0 && l.Build.Valid {
		usd, err := SpentOn(ctx, q, build, sql.NullInt64{Int64: user, Valid: true})
		if err != nil {
			return "", err
		}
		if usd >= l.Build.Float64 {
			return fmt.Sprintf("%s member per-build limit of $%.2f is reached on this build (%s $%.2f). A project owner can raise it in Kaisen settings.", who, l.Build.Float64, by, usd), nil
		}
	}
	return "", nil
}

// UniqueSlug is a free name for a build's files and its app.
func UniqueSlug(ctx context.Context, q store.Q, name string) (string, error) {
	base := Slug(name)
	for slug, n := base, 1; ; slug = base + "-" + strconv.Itoa(n) {
		taken, err := store.Count(ctx, q, "SELECT COUNT(*) FROM kaisen_builds WHERE slug = ?", slug)
		if err != nil || taken == 0 {
			return slug, err
		}
		n++
	}
}

// Head is what a list of builds shows of a build beside its own row.
type Head struct {
	Files, Questions int
	Cost             float64
	RunAt            store.Time // of the newest run
	Status, Error    sql.NullString
}

// Heads finds them for many builds at once.
func Heads(ctx context.Context, q store.Q, builds []int64) (map[int64]*Head, error) {
	out := map[int64]*Head{}
	for _, id := range builds {
		out[id] = &Head{}
	}
	files, err := store.CountBy(ctx, q, "SELECT build_id, COUNT(*) FROM kaisen_files WHERE build_id IN (%) GROUP BY build_id", builds)
	if err != nil {
		return nil, err
	}
	asked, err := store.CountBy(ctx, q, "SELECT build_id, COUNT(*) FROM kaisen_inbox WHERE build_id IN (%) AND kind = 'question' AND status = 'open' GROUP BY build_id", builds)
	if err != nil {
		return nil, err
	}
	in, args := store.In(builds)
	type cost struct {
		id  int64
		usd float64
	}
	costs, err := store.List(ctx, q, func(c *cost) []any { return []any{&c.id, &c.usd} }, "SELECT build_id, SUM(usd) FROM kaisen_events WHERE build_id IN "+in+" GROUP BY build_id", args...)
	if err != nil {
		return nil, err
	}
	type run struct {
		id            int64
		at            store.Time
		status, error sql.NullString
	}
	runs, err := store.List(ctx, q, func(r *run) []any { return []any{&r.id, &r.at, &r.status, &r.error} },
		"SELECT build_id, created_at, status, error FROM kaisen_runs WHERE id IN (SELECT MAX(id) FROM kaisen_runs WHERE build_id IN "+in+" GROUP BY build_id)", args...)
	if err != nil {
		return nil, err
	}
	for id, h := range out {
		h.Files, h.Questions = files[id], asked[id]
	}
	for _, c := range costs {
		out[c.id].Cost = c.usd
	}
	for _, r := range runs {
		h := out[r.id]
		h.RunAt, h.Status, h.Error = r.at, r.status, r.error
	}
	return out, nil
}

// RunNumbers gives each of a build's runs its place, from 1.
func RunNumbers(ctx context.Context, q store.Q, build int64) (map[int64]int, error) {
	ids, err := store.List(ctx, q, func(id *int64) []any { return []any{id} }, "SELECT id FROM kaisen_runs WHERE build_id = ? ORDER BY id", build)
	out := make(map[int64]int, len(ids))
	for i, id := range ids {
		out[*id] = i + 1
	}
	return out, err
}

// PlanItem is the question of a build's inbox that asks for a yes to its plan, or 0: the first one that a run with a plan asked.
func PlanItem(ctx context.Context, q store.Q, b *Build) (int64, error) {
	if !b.PlanFirst {
		return 0, nil
	}
	asked, err := ItemsOf(ctx, q, b.ID, "question")
	if err != nil {
		return 0, err
	}
	for _, i := range asked {
		r, err := RunByID(ctx, q, i.RunID.Int64)
		if err != nil {
			return 0, err
		}
		if r != nil && (r.Kind == "build" || r.Kind == "resume") && (len(r.Messages) == 0 || r.Messages.planned()) {
			return i.ID, nil
		}
	}
	return 0, nil
}

// BundledAt is when a build's newest bundle was made.
func BundledAt(ctx context.Context, q store.Q, build int64) (store.Time, error) {
	t, err := one(store.List(ctx, q, func(t *store.Time) []any { return []any{t} }, "SELECT created_at FROM kaisen_bundles WHERE build_id = ? ORDER BY created_at DESC LIMIT 1", build))
	if t == nil {
		return store.Time{}, err
	}
	return *t, err
}

// Bundle is the code that a preview downloads.
type Bundle struct {
	Hash, SHA256 string
	Data         []byte
}

// BundleOf finds a bundle by the hash of its token, or returns nil.
func BundleOf(ctx context.Context, q store.Q, hash string) (*Bundle, error) {
	return one(store.List(ctx, q, func(b *Bundle) []any { return []any{&b.Hash, &b.SHA256, &b.Data} }, "SELECT token_hash, sha256, `data` FROM kaisen_bundles WHERE token_hash = ?", hash))
}

// ImageFiles are a build's uploads that go with its files, with their bytes. What only the model reads isn't among them.
func ImageFiles(ctx context.Context, q store.Q, build int64) ([]File, error) {
	rows, err := store.List(ctx, q, func(f *File) []any { return []any{&f.Path, &f.Data} }, "SELECT path, `data` FROM kaisen_assets WHERE build_id = ? AND kind = 'asset' ORDER BY path", build)
	out := make([]File, len(rows))
	for i, f := range rows {
		out[i] = *f
	}
	return out, err
}

const pushStale = 15 * time.Minute

// Push is a push of a build to GitHub.
type Push struct {
	ID, Build             int64
	Status                string
	Message, Code         sql.NullString
	URL, PR               sql.NullString
	CreatedAt, FinishedAt store.Time
}

func (p *Push) fields() []any {
	return []any{&p.ID, &p.Build, &p.Status, &p.Message, &p.Code, &p.URL, &p.PR, &p.CreatedAt, &p.FinishedAt}
}

// PushByID is one of a build's pushes, or nil.
func PushByID(ctx context.Context, q store.Q, build, id int64) (*Push, error) {
	return one(store.List(ctx, q, (*Push).fields, "SELECT "+pushCols+" FROM kaisen_pushes WHERE id = ? AND build_id = ?", id, build))
}

const (
	pushCols   = "id, build_id, status, message, error_code, url, pr_url, created_at, finished_at"
	pushCutOff = "The push was interrupted (the platform restarted). Press Push again."
)

// LatestPush is a build's newest push, or nil. One that has run for too long was cut off by a restart, and says so.
func LatestPush(ctx context.Context, q store.Q, build int64, now time.Time) (*Push, error) {
	p, err := one(store.List(ctx, q, (*Push).fields, "SELECT "+pushCols+" FROM kaisen_pushes WHERE build_id = ? ORDER BY id DESC LIMIT 1", build))
	if p != nil && p.Status == "running" && p.CreatedAt.Before(now.Add(-pushStale)) {
		text := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
		p.Status, p.Code, p.FinishedAt = "error", text("interrupted"), store.At(now)
		p.Message = text(pushCutOff)
	}
	return p, err
}

// Claim gives the cost of "Improve brief" presses to the build that came from them: only the caller's own, of the same project
// and day, that no build has yet.
func Claim(ctx context.Context, tx *store.Tx, build, project, user int64, presses []int64, now time.Time) error {
	in, args := store.In(presses)
	_, err := tx.ExecContext(ctx, "UPDATE kaisen_events SET build_id = ? WHERE user_id = ? AND project_id = ? AND build_id IS NULL AND kind = 'improve' AND `at` >= ? AND id IN "+in,
		append([]any{build, user, project, ago(now, 1)}, args...)...)
	return err
}

// Add stores a new build that hasn't done anything yet.
func (b *Build) Add(ctx context.Context, db *store.DB, tx *store.Tx) (err error) {
	if b.Slug, err = UniqueSlug(ctx, tx, b.Name); err != nil {
		return err
	}
	b.Status, b.CreatedAt = "idle", store.Now()
	b.ID, err = db.Insert(ctx, tx, "INSERT INTO kaisen_builds (project_id, created_by, name, slug, brief, status, created_at, output_mode, github_repo, github_branch, push_on_finish, open_pr, "+
		"github_auth, github_token_enc, forked_from_id, forked_from_snapshot_id, plan_first, browser_errors, used_web, instructions, instructions_by, instructions_at) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", b.ProjectID, b.CreatedBy, b.Name, b.Slug, b.Brief, b.Status, b.CreatedAt, b.Output.Mode, b.Output.Repo, b.Output.Branch,
		b.Output.PushDone, b.Output.OpenPR, b.Output.Auth, b.Output.Token, b.ForkedFrom, b.ForkedPoint, b.PlanFirst, b.BrowserErrors, b.UsedWeb, b.Notes.Text, b.Notes.By, b.Notes.At)
	return err
}

// NoOutput is where a new build's files go: nowhere, until somebody downloads them.
var NoOutput = Output{Mode: "download", PushDone: true, Auth: "project"}

// Save stores where a build's files go.
func (o *Output) Save(ctx context.Context, q store.Q, build int64) error {
	_, err := q.ExecContext(ctx, "UPDATE kaisen_builds SET output_mode = ?, github_repo = ?, github_branch = ?, push_on_finish = ?, open_pr = ?, github_auth = ?, github_token_enc = ? WHERE id = ?",
		o.Mode, o.Repo, o.Branch, o.PushDone, o.OpenPR, o.Auth, o.Token, build)
	return err
}

// View is what members see of it.
func (o *Output) View(s *Settings, box *fernet.Box) pyjson.Obj {
	own, token := reveal(box, o.Token), o.TokenFor(s, box)
	return pyjson.Obj{{K: "mode", V: o.Mode}, {K: "repo", V: o.Repo}, {K: "branch", V: o.Branch}, {K: "push_on_finish", V: o.PushDone}, {K: "open_pr", V: o.OpenPR}, {K: "auth", V: o.Auth},
		{K: "token", V: SecretView(own)}, {K: "project_token_set", V: s.Token != ""}, {K: "can_push", V: o.Mode == "github" && o.Repo != "" && token != ""}}
}

// ForkName is the name of a copy of a build.
func ForkName(name string) string {
	const end = " fork"
	return cleanEnd(clip(name, MaxName-len(end), "")) + end
}

// PutSecret adds or replaces a build's secret and reports whether it is new. The caller holds the project's lock.
func PutSecret(ctx context.Context, db *store.DB, tx *store.Tx, box *fernet.Box, build int64, name, value string, by int64) (created bool, err error) {
	if err := CheckSecret(name, value); err != nil {
		return false, err
	}
	enc, err := box.Encrypt(value)
	if err != nil {
		return false, err
	}
	all, err := Secrets(ctx, tx, build)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(all, func(s *Secret) bool { return s.Name == name }) {
		_, err = tx.ExecContext(ctx, "UPDATE kaisen_secrets SET value_enc = ?, updated_by = ?, updated_at = ? WHERE build_id = ? AND name = ?", enc, by, store.Now(), build, name)
		return false, err
	}
	if len(all) >= MaxSecrets {
		return false, refusal(fmt.Sprintf("A build can have at most %d secrets. Delete one first.", MaxSecrets))
	}
	_, err = db.Insert(ctx, tx, "INSERT INTO kaisen_secrets (build_id, name, value_enc, updated_by, updated_at) VALUES (?, ?, ?, ?, ?)", build, name, enc, by, store.Now())
	return true, err
}

var uploadRef = regexp.MustCompile(`uploads/[A-Za-z0-9][A-Za-z0-9._-]*[A-Za-z0-9]`)

// Missing lists the uploads that files refer to and the build no longer has.
func Missing(files map[string]string, have []*Asset) []string {
	out := []string{}
	for p, text := range files {
		if strings.HasPrefix(p, "uploads/") {
			continue
		}
		for {
			at := uploadRef.FindStringIndex(text)
			if at == nil {
				break
			}
			if glued(text, at[0]) { // a part of a longer name
				text = text[at[0]+1:]
				continue
			}
			name := text[at[0]:at[1]]
			text = text[at[1]:]
			if !slices.Contains(out, name) && !slices.ContainsFunc(have, func(a *Asset) bool { return a.Kind == "asset" && lower(a.Path) == lower(name) }) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

func glued(s string, i int) bool {
	return i > 0 && (s[i-1] == '_' || s[i-1] == '.' || s[i-1] == '-' || s[i-1] >= '0' && s[i-1] <= '9' || s[i-1] >= 'A' && s[i-1] <= 'Z' || s[i-1] >= 'a' && s[i-1] <= 'z')
}
