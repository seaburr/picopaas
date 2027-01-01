package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

var ctx = context.Background()

func open(t testing.TB, url string) *store.DB {
	t.Helper()
	db, err := store.Open(ctx, &config.Config{DatabaseURL: url})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestCommonForm(t *testing.T) {
	db := open(t, storetest.New(t))
	id, err := db.CreateUser(ctx, "a@example.com", "x", true, 3)
	if err != nil || id != 1 {
		t.Fatal(id, err)
	}
	_, err = db.CreateUser(ctx, "a@example.com", "x", false, 3)
	if !store.IsIntegrity(err) {
		t.Errorf("a duplicate: %v", err)
	}
	if _, err := db.Insert(ctx, db, "INSERT INTO project_members (project_id, user_id, role, added_at) VALUES (99, 99, 'x', NULL)"); !store.IsIntegrity(err) {
		t.Errorf("a missing value: %v", err)
	}
	if _, err := db.ExecContext(ctx, "nonsense"); err == nil || store.IsIntegrity(err) {
		t.Errorf("nonsense: %v", err)
	}
	// Values go to the database as they are, whatever they look like, and quoted text in a query isn't translated.
	hostile := "a'b\"c\\'; DROP TABLE users;-- ? $1 `x`"
	if _, err := db.ExecContext(ctx, "INSERT INTO platform_settings (`key`, value, updated_at, updated_by) VALUES (?, ?, ?, 'what? `it''s`')", "k", hostile, store.Now()); err != nil {
		t.Fatal(err)
	}
	var value, by string
	var at store.Time
	if err := db.QueryRowContext(ctx, "SELECT value, updated_by, updated_at FROM platform_settings WHERE `key` = ? AND updated_by <> '?'", "k").Scan(&value, &by, &at); err != nil {
		t.Fatal(err)
	}
	if value != hostile || by != "what? `it's`" || !at.Valid {
		t.Errorf("%q %q", value, by)
	}
	st, err := db.RawForTests().PrepareContext(ctx, "SELECT COUNT(*) FROM users WHERE id = ? AND must_change_password = FALSE")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int
	if err := st.QueryRow(id).Scan(&n); err != nil || n != 1 {
		t.Error(n, err)
	}
}

// Twenty requests at once, one row lock, room for five (K174).
func TestRowLockHoldsACap(t *testing.T) {
	db := open(t, storetest.New(t))
	owner, err := db.CreateUser(ctx, "a@example.com", "x", true, 3)
	if err != nil {
		t.Fatal(err)
	}
	full := errors.New("full")
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			err := db.LockProjects(ctx, []int64{1}, func(tx *store.Tx) error {
				n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM api_keys WHERE user_id = ?", owner)
				if err != nil {
					return err
				}
				if n >= 5 {
					return full
				}
				_, err = db.Insert(ctx, tx, "INSERT INTO api_keys (user_id, hashed, prefix, scope, created_at) VALUES (?, ?, 'p', 'full', ?)",
					owner, strings.Repeat("x", n+1), store.Now())
				return err
			})
			if err != nil && err != full {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n, err := store.ActiveKeys(ctx, db, owner); n != 5 || err != nil {
		t.Errorf("%d keys, %v", n, err)
	}
}

func TestNamedLock(t *testing.T) {
	url := storetest.New(t)
	a, b := open(t, url), open(t, url) // two replicas
	name := "lock-" + url[len(url)-8:]
	first, err := a.TryLock(ctx, name)
	if err != nil || first == nil || !first.Held(ctx) {
		t.Fatal(first, err)
	}
	if a.Dialect == store.SQLite {
		first.Release()
		return
	}
	if l, err := b.TryLock(ctx, name); l != nil || err != nil {
		t.Fatal("two replicas hold it", err)
	}
	if l, err := a.TryLock(ctx, name); l != nil || err != nil {
		t.Fatal("one replica holds it twice", err)
	}
	other, err := b.TryLock(ctx, name+"-other")
	if err != nil || other == nil {
		t.Fatal("locks with different names collide", err)
	}
	other.Release()
	first.Release()
	if first.Held(ctx) {
		t.Error("held after its release")
	}
	second, err := b.TryLock(ctx, name)
	for i := 0; second == nil && err == nil && i < 100; i++ { // the server notices the closed connection a moment later
		second, err = b.TryLock(ctx, name)
	}
	if err != nil || second == nil || !second.Held(ctx) {
		t.Fatal("still taken after the release", err)
	}
	second.Release()
	b.Close()
	if _, err := b.TryLock(ctx, name); err == nil {
		t.Error("a lock from a closed database")
	}
}

func TestPurgeAudit(t *testing.T) {
	db := open(t, storetest.New(t))
	limit := store.At(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	var values []string
	for i := range 5100 { // more than one batch, in no order, with newer rows between
		at := "2026-05-31 23:59:59.000000" // as SQLAlchemy writes it to SQLite
		if i%50 == 0 {
			at = "2026-06-01 00:00:00.000000"
		}
		values = append(values, "('"+at+"', 'x')")
	}
	if _, err := db.RawForTests().Exec("INSERT INTO audit_log (at, action) VALUES " + strings.Join(values, ", ")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{4998, 0} {
		if n, err := db.PurgeAudit(ctx, limit); n != want || err != nil {
			t.Errorf("deleted %d, want %d: %v", n, want, err)
		}
	}
	for q, want := range map[string]int{"SELECT COUNT(*) FROM audit_log WHERE action = 'x'": 102, "SELECT COUNT(*) FROM audit_log WHERE action = 'audit.purge' AND actor_email = 'system' AND detail = 'cutoff=2026-06-01T00:00:00.000000 rows=4998'": 1} {
		var n int
		if err := db.RawForTests().QueryRow(q).Scan(&n); n != want || err != nil {
			t.Errorf("%s: %d, want %d: %v", q, n, want, err)
		}
	}
	db.Close()
	if _, err := db.PurgeAudit(ctx, limit); err == nil {
		t.Error("purged a closed database")
	}
}
