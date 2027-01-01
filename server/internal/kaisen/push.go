package kaisen

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Pushes of a build's files. Port of app/kaisen/pushing.py. A push is a row that says how it goes: the button starts one and
// the page asks for it until it has ended.

// TokenFor is the GitHub token that pushes use: the build's own or the project's.
func (o *Output) TokenFor(s *Settings, box *fernet.Box) string {
	if o.Auth == "build" {
		return reveal(box, o.Token)
	}
	return s.Token
}

// ExpirePushes ends the pushes of a build that a restart cut off.
func ExpirePushes(ctx context.Context, q store.Q, build int64, now time.Time) error {
	_, err := q.ExecContext(ctx, "UPDATE kaisen_pushes SET status = 'error', error_code = 'interrupted', message = ?, finished_at = ? WHERE build_id = ? AND status = 'running' AND created_at < ?",
		pushCutOff, store.At(now), build, store.At(now.Add(-pushStale)))
	return err
}

// StartPush makes the row of a new push, or returns the one that is still running. It needs the project's lock.
func StartPush(ctx context.Context, db *store.DB, tx *store.Tx, build, user int64, now time.Time) (p *Push, isNew bool, err error) {
	if err := ExpirePushes(ctx, tx, build, now); err != nil {
		return nil, false, err
	}
	if p, err = LatestPush(ctx, tx, build, now); err != nil || p != nil && p.Status == "running" {
		return p, false, err
	}
	id, err := db.Insert(ctx, tx, "INSERT INTO kaisen_pushes (build_id, started_by, status, created_at) VALUES (?, ?, 'running', ?)", build, user, store.At(now))
	if err != nil {
		return nil, false, err
	}
	p, err = PushByID(ctx, tx, build, id)
	return p, true, err
}

// commit is what a push of the build sends, but for the files.
func (b *Build) commit(ctx context.Context, q store.Q) (Commit, error) {
	c := Commit{Repo: b.Output.Repo, Slug: b.Slug, Branch: b.Output.Branch, Message: "Kaisen: " + b.Name, OpenPR: b.Output.OpenPR, Build: b.ID}
	said := "Pushed to " + branchURL(c.Repo, c.target()) // the inbox has every push, the automatic ones too
	texts, err := store.List(ctx, q, func(s *string) []any { return []any{s} }, "SELECT text FROM kaisen_inbox WHERE build_id = ? AND kind = 'push'", b.ID)
	c.Known = slices.ContainsFunc(texts, func(s *string) bool {
		rest, ok := strings.CutPrefix(*s, said)
		return ok && (rest == "" || strings.HasPrefix(rest, " (") || strings.HasPrefix(rest, ". "))
	})
	return c, err
}

// PushFiles sends a build's files to the repository in its output settings. Without any it returns nil.
func PushFiles(ctx context.Context, q store.Q, hub GitHub, b *Build, token string, hide *Mask) (*Pushed, error) {
	files, err := Files(ctx, q, b.ID)
	if err != nil {
		return nil, err
	}
	c, err := b.commit(ctx, q)
	if err != nil {
		return nil, err
	}
	var skipped []string
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if HoldsSecrets(p) {
			skipped = append(skipped, p)
		} else { // a secret may have been saved after the file was written
			c.Files = append(c.Files, File{p, []byte(hide.Hide(files[p]))})
		}
	}
	if len(c.Files) == 0 {
		return nil, nil
	}
	if ParseFoundation(files[manifestPath]).On {
		c.Files = append(c.Files, File{NoticePath, []byte(Notice(b.Slug))})
	}
	images, err := ImageFiles(ctx, q, b.ID) // references never leave
	if err != nil {
		return nil, err
	}
	c.Files = append(c.Files, images...)
	out, err := hub.Push(ctx, token, c)
	if err != nil {
		return nil, err
	}
	out.Skipped = skipped
	return out, nil
}

// Say tells how a push went.
func (p *Pushed) Say() string {
	if p == nil {
		return "Nothing to push yet."
	}
	s := "Pushed to " + p.URL
	if p.PR != "" {
		s += " (PR: " + p.PR + ")"
	}
	if p.Seeded {
		s += " (empty repo was seeded)"
	}
	if len(p.Skipped) > 0 {
		s += ". Not pushed because they look like secrets: " + strings.Join(p.Skipped, ", ")
	}
	return s
}

// EndPush records how a push went, for the page and in the build's inbox. If the code was changed outside
// Kaisen, the build moves out. The error it returns is one that people can't act on.
func EndPush(ctx context.Context, db *store.DB, b *Build, id, user int64, went *Pushed, failed error, hide *Mask) error {
	status, code, text := "done", "", went.Say()
	var no *GitHubError
	switch {
	case errors.As(failed, &no):
		status, code, text, failed = "error", no.Code, no.Text, nil
	case failed != nil:
		status, code, text = "error", "internal", "Pushing failed unexpectedly. Try again; if it keeps failing, ask a platform admin to check the logs."
	}
	if no != nil && no.Code == EditedOutside {
		said, err := noticed(ctx, db, b, sql.NullInt64{Int64: user, Valid: true}, no)
		if err != nil {
			failed = err
		} else {
			text = said
		}
	}
	text = hide.Hide(text)
	if went == nil {
		went = &Pushed{}
	}
	if no != nil {
		went.URL = no.URL
	}
	null := func(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
	return errors.Join(failed, db.Tx(ctx, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE kaisen_pushes SET status = ?, message = ?, error_code = ?, url = ?, pr_url = ?, finished_at = ? WHERE id = ?",
			status, text, null(code), null(went.URL), null(went.PR), store.Now(), id); err != nil {
			return err
		}
		return Tell(ctx, db, tx, b.ID, sql.NullInt64{}, "push", text, "closed")
	}))
}
