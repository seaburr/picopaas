// Package ratelimit is the database-backed fixed-window throttle (table auth_throttle), shared by all replicas and by the
// Python server: same keys, same windows. Port of app/ratelimit.py.
//
// Every check fails open: if the store errors, the request goes through and the error is logged.
package ratelimit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Denied is a refusal: a 429 with Retry-After.
type Denied struct {
	Detail string
	Wait   int // seconds
}

func (d *Denied) Error() string { return d.Detail }

const tooMany = "Too many attempts. Wait a few minutes and try again."

const flushEvery = 5 * time.Second

// Limiter holds the limits and the pending count of invalid API keys.
type Limiter struct {
	db  *store.DB
	cfg *config.Config

	writes  atomic.Int64
	mu      sync.Mutex
	pending map[string]int // minute bucket -> bearers that matched no key, not yet written (K158)
	flushed time.Time
}

// New builds a Limiter.
func New(db *store.DB, cfg *config.Config) *Limiter {
	return &Limiter{db: db, cfg: cfg, pending: map[string]int{}}
}

func key(kind, value string) string {
	h := sha256.Sum256([]byte(kind + ":" + value))
	return hex.EncodeToString(h[:])
}

func emailKey(email string) string {
	return key("login-email", strings.ToLower(strings.TrimSpace(email)))
}

// safe runs fn and swallows everything but a refusal.
func (l *Limiter) safe(what string, fn func() error) error {
	if !l.cfg.RateLimit {
		return nil
	}
	err := fn()
	var d *Denied
	if err == nil || errors.As(err, &d) {
		return err
	}
	slog.Error("auth throttle failed; failing open", "check", what, "err", err)
	return nil
}

func (l *Limiter) row(ctx context.Context, k string) (start store.Time, count int, err error) {
	err = l.db.QueryRowContext(ctx, "SELECT window_start, count FROM auth_throttle WHERE `key` = ?", k).Scan(&start, &count)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return start, count, err
}

// remaining is how many seconds until k may try again; 0 while it is under the limit.
func (l *Limiter) remaining(ctx context.Context, k string, limit, window int) (int, error) {
	start, count, err := l.row(ctx, k)
	if err != nil || !start.Valid || count < limit {
		return 0, err
	}
	left := time.Until(start.Add(time.Duration(window) * time.Second))
	if left <= 0 {
		return 0, nil
	}
	return max(1, int(left/time.Second)), nil
}

func (l *Limiter) add(ctx context.Context, k string, n int) error {
	_, err := l.db.ExecContext(ctx, "INSERT INTO auth_throttle (`key`, window_start, count) VALUES (?, ?, ?)", k, store.Now(), n)
	if store.IsIntegrity(err) { // the row exists, or another replica inserted it first
		_, err = l.db.ExecContext(ctx, "UPDATE auth_throttle SET count = count + ? WHERE `key` = ?", n, k)
	}
	return err
}

func (l *Limiter) bump(ctx context.Context, k string, window int) error {
	start, _, err := l.row(ctx, k)
	if err != nil {
		return err
	}
	switch {
	case !start.Valid:
		return l.add(ctx, k, 1)
	case time.Since(start.Time) >= time.Duration(window)*time.Second: // one of several at the same time starts a new window
		res, err := l.db.ExecContext(ctx, "UPDATE auth_throttle SET window_start = ?, count = 1 WHERE `key` = ? AND window_start <= ?",
			store.Now(), k, store.At(time.Now().Add(-time.Duration(window)*time.Second)))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
	}
	_, err = l.db.ExecContext(ctx, "UPDATE auth_throttle SET count = count + 1 WHERE `key` = ?", k)
	return err
}

// take counts one attempt against each of the limits, or refuses when one of them is used up. Attempts at the same time all
// pass the first look, so there is a second one after counting. What is refused at the first look isn't counted.
func (l *Limiter) take(ctx context.Context, limits []limit) error {
	look := func(extra int) error {
		wait := 0
		for _, x := range limits {
			w, err := l.remaining(ctx, x.key, x.max+extra, x.window)
			if err != nil {
				return err
			}
			wait = max(wait, w)
		}
		if wait > 0 {
			return &Denied{tooMany, wait}
		}
		return nil
	}
	if err := look(0); err != nil {
		return err
	}
	if err := l.bumpAll(ctx, limits); err != nil {
		return err
	}
	return look(1)
}

// prune drops old rows on one write in fifty.
func (l *Limiter) prune(ctx context.Context) error {
	if l.writes.Add(1)%50 != 0 {
		return nil
	}
	keep := max(config.LoginWindow, config.RegisterWindow, config.KeyHourWindow, config.InvalidKeyRetain) + 60
	_, err := l.db.ExecContext(ctx, "DELETE FROM auth_throttle WHERE window_start < ?", store.At(time.Now().Add(-time.Duration(keep)*time.Second)))
	return err
}

type limit struct {
	key         string
	max, window int
	refusal     func(wait int) error
}

// first returns the refusal of the first limit that is used up.
func (l *Limiter) first(ctx context.Context, limits []limit) error {
	for _, x := range limits {
		wait, err := l.remaining(ctx, x.key, x.max, x.window)
		if err != nil {
			return err
		}
		if wait > 0 {
			return x.refusal(wait)
		}
	}
	return nil
}

func (l *Limiter) bumpAll(ctx context.Context, limits []limit) error {
	if err := l.prune(ctx); err != nil {
		return err
	}
	for _, x := range limits {
		if err := l.bump(ctx, x.key, x.window); err != nil {
			return err
		}
	}
	return nil
}

// CheckLogin refuses when the email or the client IP is locked out, whether or not the account exists. The attempt counts as a
// failure until LoginPassed takes it back: counting only after the password check would let any number of attempts at the same
// time through.
func (l *Limiter) CheckLogin(ctx context.Context, ip, email string) error {
	return l.safe("check_login", func() error {
		return l.take(ctx, []limit{{key: emailKey(email), max: config.LoginEmailMaxFails, window: config.LoginWindow}, {key: key("login-ip", ip), max: l.cfg.LoginIPMaxFails, window: config.LoginWindow}})
	})
}

// LoginPassed forgets an email's failures, and takes this attempt back from the client IP.
func (l *Limiter) LoginPassed(ctx context.Context, ip, email string) {
	l.ClearLogin(ctx, email)
	_ = l.safe("login_passed", func() error {
		_, err := l.db.ExecContext(ctx, "UPDATE auth_throttle SET count = count - 1 WHERE `key` = ? AND count > 0", key("login-ip", ip))
		return err
	})
}

// ClearLogin forgets an email's failures after a login that worked.
func (l *Limiter) ClearLogin(ctx context.Context, email string) {
	_ = l.safe("clear_login_failures", func() error {
		_, err := l.db.ExecContext(ctx, "DELETE FROM auth_throttle WHERE `key` = ?", emailKey(email))
		return err
	})
}

// CheckRegister counts a signup attempt against the client IP and refuses past the cap.
func (l *Limiter) CheckRegister(ctx context.Context, ip string) error {
	return l.one(ctx, "check_register", key("register-ip", ip), l.cfg.RegisterIPMax, config.RegisterWindow)
}

// one counts a call against one key and refuses past the cap.
func (l *Limiter) one(ctx context.Context, what, k string, most, window int) error {
	return l.safe(what, func() error { return l.take(ctx, []limit{{key: k, max: most, window: window}}) })
}

// CheckSleep counts putting an app to sleep or waking it. Each has it deployed again.
func (l *Limiter) CheckSleep(ctx context.Context, app int64) error {
	return l.one(ctx, "check_sleep_wake", key("sleep-wake-app", strconv.FormatInt(app, 10)), config.SleepMax, config.HourWindow)
}

// CheckNotifyTest counts a user's test messages.
func (l *Limiter) CheckNotifyTest(ctx context.Context, user int64) error {
	return l.one(ctx, "check_notify_test", key("notify-test-user", strconv.FormatInt(user, 10)), config.NotifyTestMax, config.HourWindow)
}

// CheckRegistryLogin counts the registry logins that a user sends, so that nobody guesses passwords through the platform.
func (l *Limiter) CheckRegistryLogin(ctx context.Context, user int64) error {
	return l.one(ctx, "check_registry_login", key("registry-login-user", strconv.FormatInt(user, 10)), config.RegistryLoginMax, config.HourWindow)
}

// CheckHook counts a call of an app's deploy hook, from wherever.
func (l *Limiter) CheckHook(ctx context.Context, app int64) error {
	return l.one(ctx, "check_deploy_hook_token", key("deploy-hook-app", strconv.FormatInt(app, 10)), l.cfg.HookTokenMax, config.HookWindow)
}

// CheckHookIP counts a call of any deploy hook against the client IP. One that sent too many unknown tokens is refused too,
// before its token is looked up.
func (l *Limiter) CheckHookIP(ctx context.Context, ip string) error {
	return l.safe("check_deploy_hook_ip", func() error {
		k := key("deploy-hook-ip", ip)
		calls, err := l.remaining(ctx, k, l.cfg.HookIPMax, config.HookWindow)
		if err != nil {
			return err
		}
		guesses, err := l.remaining(ctx, key("deploy-hook-invalid-ip", ip), l.cfg.HookInvalidMax, config.HookInvalidWindow)
		if err != nil {
			return err
		}
		if w := max(calls, guesses); w > 0 {
			return &Denied{tooMany, w}
		}
		return l.bumpAll(ctx, []limit{{key: k, window: config.HookWindow}})
	})
}

// CheckBundle counts a preview's download of its code against the client IP, whether or not its token is known.
func (l *Limiter) CheckBundle(ctx context.Context, ip string) error {
	return l.one(ctx, "check_bundle_fetch", key("kaisen-bundle-ip", ip), l.cfg.KaisenBundleMax, config.HourWindow)
}

// HookUnknown counts a token that no deploy hook has.
func (l *Limiter) HookUnknown(ctx context.Context, ip string) {
	_ = l.safe("record_deploy_hook_invalid", func() error { return l.bump(ctx, key("deploy-hook-invalid-ip", ip), config.HookInvalidWindow) })
}

// several counts one attempt against each of the keys, unless one of them is past the cap.
func (l *Limiter) several(ctx context.Context, what string, keys []string, most, window int) error {
	return l.safe(what, func() error {
		var limits []limit
		for _, k := range keys {
			limits = append(limits, limit{key: k, max: most, window: window})
		}
		return l.take(ctx, limits)
	})
}

// CheckInviteAccept counts an attempt to accept an invite, with a valid token or not, against the user and the client IP.
func (l *Limiter) CheckInviteAccept(ctx context.Context, ip string, userID int64) error {
	return l.several(ctx, "check_invite_accept", []string{key("invite-user", strconv.FormatInt(userID, 10)), key("invite-ip", ip)}, l.cfg.InviteAcceptMax, config.InviteAcceptWindow)
}

// CheckUpload counts an attempt to upload a file, also one that gets refused, against the user, the project and the client IP.
func (l *Limiter) CheckUpload(ctx context.Context, ip string, user, project int64) error {
	keys := []string{key("kaisen-upload-user", strconv.FormatInt(user, 10)), key("kaisen-upload-project", strconv.FormatInt(project, 10)), key("kaisen-upload-ip", ip)}
	return l.several(ctx, "check_upload", keys, config.KaisenUploadMax, config.HourWindow)
}

// RootKeyFailed counts a wrong root key against the client IP and refuses past the cap. The right key never gets here, so
// a flood of bad attempts can't lock the operator out.
func (l *Limiter) RootKeyFailed(ctx context.Context, ip string) error {
	return l.one(ctx, "record_root_key_failure", key("root-key-ip", ip), l.cfg.RootKeyMaxFails, config.RootKeyWindow)
}

// CheckKeyBudget counts one request by a valid API key and refuses past its minute or hour budget. The check comes before
// the count, so a refused request doesn't extend its own lockout. The first refusal in a window is audited.
func (l *Limiter) CheckKeyBudget(ctx context.Context, k *store.APIKey) error {
	return l.safe("check_api_key_budget", func() error {
		id := strconv.FormatInt(k.ID, 10)
		mk := func(name string, n, window int) limit {
			return limit{key("api-key-"+name, id), n, window, func(wait int) error {
				if err := l.auditFirstRefusal(ctx, k, name, key("api-key-refused-"+name, id), window); err != nil {
					return err
				}
				return &Denied{fmt.Sprintf("This API key made too many requests (%d per %s). Try again in %d seconds.", n, name, wait), wait}
			}}
		}
		limits := []limit{mk("minute", l.cfg.KeyRatePerMinute, config.KeyMinuteWindow), mk("hour", l.cfg.KeyRatePerHour, config.KeyHourWindow)}
		if err := l.first(ctx, limits); err != nil {
			return err
		}
		return l.bumpAll(ctx, limits)
	})
}

func (l *Limiter) auditFirstRefusal(ctx context.Context, k *store.APIKey, window, dedupe string, seconds int) error {
	if wait, err := l.remaining(ctx, dedupe, 1, seconds); err != nil || wait > 0 {
		return err
	}
	if err := l.bump(ctx, dedupe, seconds); err != nil {
		return err
	}
	owner, err := l.db.UserByID(ctx, k.UserID)
	if err != nil {
		return err
	}
	email := ""
	if owner != nil {
		email = owner.Email
	}
	l.db.Audit(ctx, nil, email, "api_key.rate_limited", "user", k.UserID, fmt.Sprintf("key_id=%d window=%s", k.ID, window))
	return nil
}

// CheckInvalidKeyIP is for a bearer that matched no key: it refuses once this client IP has sent too many. A valid key
// never gets here, so an address's bad history can't block it.
func (l *Limiter) CheckInvalidKeyIP(ctx context.Context, ip string) error {
	return l.safe("check_invalid_api_key_ip", func() error {
		refuse := func(w int) error { return &Denied{"Too many invalid API keys from this address. Try again later.", w} }
		limits := []limit{
			{key("invalid-key-ip-60", ip), l.cfg.InvalidKeyIPPerMinute, config.KeyMinuteWindow, refuse},
			{key("invalid-key-ip-3600", ip), l.cfg.InvalidKeyIPPerHour, config.KeyHourWindow, refuse},
		}
		if err := l.first(ctx, limits); err != nil {
			return err
		}
		return l.bumpAll(ctx, limits)
	})
}

// RecordInvalidKey counts a bearer that matched no key in the current minute's global row, which feeds a security alert.
// Counts are written in batches, so a flood costs at most one write per process every few seconds (K158).
func (l *Limiter) RecordInvalidKey(ctx context.Context) {
	_ = l.safe("flush_invalid_api_keys", func() error {
		bucket := "invalid-api-key:global:" + time.Now().UTC().Format("200601021504")
		l.mu.Lock()
		l.pending[bucket]++
		due := time.Since(l.flushed) >= flushEvery || len(l.pending) > 1
		if !due {
			l.mu.Unlock()
			return nil
		}
		batch := l.pending
		l.pending, l.flushed = map[string]int{}, time.Now()
		l.mu.Unlock()
		if err := l.prune(ctx); err != nil {
			return err
		}
		for k, n := range batch {
			if err := l.add(ctx, k, n); err != nil {
				return err
			}
		}
		return nil
	})
}

// CheckImprove counts a press of Improve brief, which calls the model.
func (l *Limiter) CheckImprove(ctx context.Context, user int64) error {
	return l.several(ctx, "check_improve_brief", []string{key("kaisen-improve-user", strconv.FormatInt(user, 10))}, l.cfg.KaisenImproveMax, config.HourWindow)
}
