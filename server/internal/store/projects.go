package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Project is a row of projects.
type Project struct {
	ID          int64
	Name, Slug  string
	Personal    bool
	AppLimit    sql.NullInt64
	CreatedBy   int64
	CreatedAt   Time
	Status      string
	SuspendedAt Time
	Reason      sql.NullString

	SuspendedBy                       sql.NullInt64
	ByUser                            bool // suspended only because its owner's account is
	Uploads, WebSearch, BrowserErrors bool // Kaisen features
}

// Membership is a live project with one member's role in it.
type Membership struct {
	Project
	UserID int64
	Role   string
}

const projectCols = "p.id, p.name, p.slug, p.is_personal, p.app_limit, p.created_by, p.created_at, p.status, p.suspended_at, p.suspended_reason, " +
	"p.suspended_by, p.suspended_by_user, p.kaisen_uploads_enabled, p.kaisen_web_search_enabled, p.kaisen_browser_errors_enabled"

func (p *Project) fields() []any {
	return []any{&p.ID, &p.Name, &p.Slug, &p.Personal, &p.AppLimit, &p.CreatedBy, &p.CreatedAt, &p.Status, &p.SuspendedAt, &p.Reason,
		&p.SuspendedBy, &p.ByUser, &p.Uploads, &p.WebSearch, &p.BrowserErrors}
}

func none[T any](v *T, err error) (*T, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

// List runs a query and scans each row into the fields of a new T.
func List[T any](ctx context.Context, q Q, fields func(*T) []any, query literal, args ...any) ([]*T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*T
	for rows.Next() {
		v := new(T)
		if err := rows.Scan(fields(v)...); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// In is "(?, ?, ?)" and its arguments. An empty list matches nothing.
func In[T any](ids []T) (literal, []any) {
	if len(ids) == 0 {
		return "(NULL)", nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return literal("(" + strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + ")"), args
}

// Projects lists the projects (as p) that match a condition; more may add a join, an order and a limit.
func Projects(ctx context.Context, q Q, more literal, args ...any) ([]*Project, error) {
	return List(ctx, q, func(p *Project) []any { return p.fields() }, "SELECT "+projectCols+" FROM projects p "+more, args...)
}

// LiveProject returns nil when the project doesn't exist or was deleted.
func LiveProject(ctx context.Context, q Q, id int64) (*Project, error) {
	p := &Project{}
	return none(p, q.QueryRowContext(ctx, "SELECT "+projectCols+" FROM projects p WHERE p.id = ? AND p.deleted_at IS NULL", id).Scan(p.fields()...))
}

// MembershipOf returns nil when the user isn't a member or the project was deleted.
func MembershipOf(ctx context.Context, q Q, projectID, userID int64) (*Membership, error) {
	m := &Membership{UserID: userID}
	return none(m, q.QueryRowContext(ctx, "SELECT "+projectCols+", m.role FROM project_members m JOIN projects p ON p.id = m.project_id "+
		"WHERE m.project_id = ? AND m.user_id = ? AND p.deleted_at IS NULL", projectID, userID).Scan(append(m.fields(), &m.Role)...))
}

// Memberships lists a user's live projects, the personal one first.
func Memberships(ctx context.Context, q Q, userID int64) ([]*Membership, error) {
	return List(ctx, q, func(m *Membership) []any { m.UserID = userID; return append(m.fields(), &m.Role) },
		"SELECT "+projectCols+", m.role FROM project_members m JOIN projects p ON p.id = m.project_id "+
			"WHERE m.user_id = ? AND p.deleted_at IS NULL ORDER BY p.is_personal DESC, p.name", userID)
}

// Count runs a query that returns one number.
func Count(ctx context.Context, q Q, query literal, args ...any) (n int, err error) {
	err = q.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// CountBy runs a "SELECT id, COUNT(*) ... WHERE x IN (%) ... GROUP BY id" query, with (%) replaced by the ids.
func CountBy(ctx context.Context, q Q, query literal, ids []int64) (map[int64]int, error) {
	in, args := In(ids)
	type row struct {
		id int64
		n  int
	}
	rows, err := List(ctx, q, func(r *row) []any { return []any{&r.id, &r.n} }, literal(strings.Replace(string(query), "(%)", string(in), 1)), args...)
	out := make(map[int64]int, len(rows))
	for _, r := range rows {
		out[r.id] = r.n
	}
	return out, err
}

// Locks are the rows that a transaction locks before it does anything else. They are always taken in this order, so two
// transactions never wait for each other.
type Locks struct {
	Platform bool  // what counts for the whole platform: how many apps have a volume, how many runs are active
	User     int64 // how many projects and keys an account has
	Projects []int64
	App      int64
}

// Locked runs fn in a transaction that holds the locks. They come before the first ordinary read, so everything fn reads
// includes what the previous holder committed (K174).
func (db *DB) Locked(ctx context.Context, l Locks, fn func(*Tx) error) error {
	return db.Tx(ctx, func(tx *Tx) error {
		lock := func(query literal, args ...any) error {
			_, err := List(ctx, tx, func(id *int64) []any { return []any{id} }, query+db.ForUpdate(), args...)
			return err
		}
		if l.Platform { // no row stands for these counts, so everyone who changes one locks the one row of this table
			if err := lock("SELECT id FROM platform_init WHERE id = 1"); err != nil {
				return err
			}
		}
		if l.User != 0 {
			if err := lock("SELECT id FROM users WHERE id = ?", l.User); err != nil {
				return err
			}
		}
		if len(l.Projects) > 0 {
			in, args := In(l.Projects)
			if err := lock("SELECT id FROM projects WHERE id IN "+in+" ORDER BY id", args...); err != nil {
				return err
			}
		}
		if l.App != 0 {
			if err := lock("SELECT id FROM apps WHERE id = ?", l.App); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

// LockProjects is Locked for projects alone.
func (db *DB) LockProjects(ctx context.Context, ids []int64, fn func(*Tx) error) error {
	return db.Locked(ctx, Locks{Projects: ids}, fn)
}

// CreateProject inserts a shared project owned by userID.
func (db *DB) CreateProject(ctx context.Context, tx *Tx, name, slug string, userID int64) (int64, error) {
	return db.insertProject(ctx, tx, name, slug, false, userID)
}

func (db *DB) insertProject(ctx context.Context, q Q, name, slug string, personal bool, owner int64) (int64, error) {
	now := Now()
	id, err := db.Insert(ctx, q, "INSERT INTO projects (name, slug, is_personal, created_by, created_at, status, suspended_by_user, "+
		"kaisen_uploads_enabled, kaisen_browser_errors_enabled, kaisen_web_search_enabled) VALUES (?, ?, ?, ?, ?, 'active', FALSE, FALSE, FALSE, TRUE)",
		name, slug, personal, owner, now)
	if err != nil {
		return 0, err
	}
	return id, AddMember(ctx, q, id, owner, "owner")
}

// AddMember inserts a membership.
func AddMember(ctx context.Context, q Q, projectID, userID int64, role string) error {
	_, err := q.ExecContext(ctx, "INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (?, ?, ?, ?)", projectID, userID, role, Now())
	return err
}

// Invite is a row of project_invites.
type Invite struct {
	ID, ProjectID                           int64
	Email                                   sql.NullString
	Role                                    string
	CreatedAt, ExpiresAt, Accepted, Revoked Time
}

const inviteCols = "id, project_id, email, role, created_at, expires_at, accepted_at, revoked_at"

func (i *Invite) fields() []any {
	return []any{&i.ID, &i.ProjectID, &i.Email, &i.Role, &i.CreatedAt, &i.ExpiresAt, &i.Accepted, &i.Revoked}
}

// FindInvite returns one invite by a condition, or nil.
func FindInvite(ctx context.Context, q Q, where literal, args ...any) (*Invite, error) {
	i := &Invite{}
	return none(i, q.QueryRowContext(ctx, "SELECT "+inviteCols+" FROM project_invites WHERE "+where, args...).Scan(i.fields()...))
}

// OpenInvites lists a project's invites that can still be accepted.
func OpenInvites(ctx context.Context, q Q, projectID int64) ([]*Invite, error) {
	return List(ctx, q, func(i *Invite) []any { return i.fields() }, "SELECT "+inviteCols+" FROM project_invites WHERE project_id = ? "+
		"AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > ? ORDER BY id", projectID, Now())
}

// Totals are how much the platform has of everything, for its metrics.
type Totals struct{ Users, Apps, MySQL, Postgres, Volumes, Buckets, Databases int }

// Totals counts everything that isn't deleted.
func (db *DB) Totals(ctx context.Context) (t Totals, err error) {
	err = db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM users WHERE status NOT IN ('deleted', 'rejected')), "+
		"(SELECT COUNT(*) FROM apps WHERE deleted_at IS NULL), "+
		"(SELECT COUNT(*) FROM db_servers WHERE engine != 'pg'), (SELECT COUNT(*) FROM db_servers WHERE engine = 'pg'), "+
		"(SELECT COUNT(*) FROM apps WHERE deleted_at IS NULL AND volume_size_gi IS NOT NULL), "+
		"(SELECT COUNT(*) FROM app_storage s JOIN apps a ON a.id = s.app_id WHERE a.deleted_at IS NULL), "+
		"(SELECT COUNT(*) FROM app_databases d JOIN apps a ON a.id = d.app_id WHERE a.deleted_at IS NULL)").
		Scan(&t.Users, &t.Apps, &t.MySQL, &t.Postgres, &t.Volumes, &t.Buckets, &t.Databases)
	return t, err
}
