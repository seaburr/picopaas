package ratelimit

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

var ctx = context.Background()

func setup(t *testing.T) *Limiter {
	t.Helper()
	db, err := store.Open(ctx, &config.Config{DatabaseURL: storetest.New(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(db, &config.Config{RateLimit: true, LoginIPMaxFails: 3, InviteAcceptMax: 2, RootKeyMaxFails: 2, KeyRatePerMinute: 2, KeyRatePerHour: 3,
		InvalidKeyIPPerMinute: 2, InvalidKeyIPPerHour: 3})
}

// age moves every window into the past.
func (l *Limiter) age(t *testing.T, d time.Duration) {
	t.Helper()
	if _, err := l.db.RawForTests().Exec("UPDATE auth_throttle SET window_start = ?", store.At(time.Now().Add(-d))); err != nil {
		t.Fatal(err)
	}
}

func denied(err error) *Denied {
	var d *Denied
	errors.As(err, &d)
	return d
}

func TestWindows(t *testing.T) {
	l := setup(t)
	k := &store.APIKey{ID: 7, UserID: 1}
	for name, c := range map[string]struct {
		call   func() error
		free   int
		window int
	}{
		"invites": {func() error { return l.CheckInviteAccept(ctx, "1.1.1.1", 1) }, 2, config.InviteAcceptWindow},
		"root":    {func() error { return l.RootKeyFailed(ctx, "1.1.1.1") }, 2, config.RootKeyWindow},
		"key":     {func() error { return l.CheckKeyBudget(ctx, k) }, 2, config.KeyMinuteWindow},
		"bad key": {func() error { return l.CheckInvalidKeyIP(ctx, "1.1.1.1") }, 2, config.KeyMinuteWindow},
	} {
		for i := range c.free {
			if err := c.call(); err != nil {
				t.Fatalf("%s: request %d: %v", name, i+1, err)
			}
		}
		for range 3 { // a refused request doesn't extend the lockout
			d := denied(c.call())
			if d == nil || d.Wait < 1 || d.Wait > c.window {
				t.Fatalf("%s: %+v", name, d)
			}
		}
		l.age(t, time.Duration(c.window)*time.Second-1500*time.Millisecond)
		if d := denied(c.call()); d == nil || d.Wait != 1 {
			t.Errorf("%s: at the end of the window: %+v", name, d)
		}
		l.age(t, time.Duration(c.window+1)*time.Second)
		if err := c.call(); err != nil {
			t.Errorf("%s: after the window: %v", name, err)
		}
	}
	// The first refusal of a key in a window is audited, also when its owner is gone; the next ones aren't.
	n, err := store.Count(ctx, l.db, "SELECT COUNT(*) FROM audit_log WHERE action = 'api_key.rate_limited'")
	if err != nil || n < 1 || n > 2 {
		t.Errorf("%d audit rows, %v", n, err)
	}
}

func TestTwoReplicasInsertTheSameRow(t *testing.T) {
	l := setup(t)
	for range 2 {
		if err := l.add(ctx, "k", 2); err != nil {
			t.Fatal(err)
		}
	}
	if _, n, _ := l.row(ctx, "k"); n != 4 {
		t.Errorf("count %d", n)
	}
}

func TestInvalidKeysAreWrittenInBatches(t *testing.T) {
	l := setup(t)
	total := func() int {
		n, err := store.Count(ctx, l.db, "SELECT COALESCE(SUM(count), 0) FROM auth_throttle WHERE `key` LIKE 'invalid-api-key:global:%'")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	l.RecordInvalidKey(ctx)
	if total() != 1 {
		t.Error("the first one is written at once")
	}
	for range 100 {
		l.RecordInvalidKey(ctx)
	}
	if n := total(); n != 1 && n != 101 { // 101 if the minute turned over in between
		t.Errorf("a flood wrote %d", n)
	}
	l.flushed = time.Now().Add(-flushEvery)
	l.RecordInvalidKey(ctx)
	if total() != 102 {
		t.Errorf("%d of 102 counted", total())
	}
}

func TestPrune(t *testing.T) {
	l := setup(t)
	if err := l.add(ctx, "old", 1); err != nil {
		t.Fatal(err)
	}
	l.age(t, 30*24*time.Hour)
	for range 50 {
		if err := l.prune(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if start, _, _ := l.row(ctx, "old"); start.Valid {
		t.Error("a month-old row is still there")
	}
}

// With its table gone every check lets the request through: a throttle must not take the login down with it.
func TestFailsOpen(t *testing.T) {
	l := setup(t)
	k := &store.APIKey{ID: 7, UserID: 1}
	calls := map[string]func() error{
		"invite": func() error { return l.CheckInviteAccept(ctx, "1.1.1.1", 1) }, "root": func() error { return l.RootKeyFailed(ctx, "1.1.1.1") },
		"key": func() error { return l.CheckKeyBudget(ctx, k) }, "bad key": func() error { return l.CheckInvalidKeyIP(ctx, "1.1.1.1") },
		"register": func() error { return l.CheckRegister(ctx, "1.1.1.1") },
	}
	if _, err := l.db.RawForTests().Exec("DROP TABLE auth_throttle"); err != nil {
		t.Fatal(err)
	}
	for name, call := range calls {
		if err := call(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	l.RecordInvalidKey(ctx)
	if l.bump(ctx, "k", 1) == nil || l.auditFirstRefusal(ctx, k, "minute", "k", 60) == nil {
		t.Error("the error is hidden from the caller")
	}
	l.cfg.RateLimit = false
	if l.safe("x", func() error { return &Denied{} }) != nil || strings.Contains((&Denied{Detail: "x"}).Error(), " ") {
		t.Error("RATE_LIMIT_ENABLED=0")
	}
}
