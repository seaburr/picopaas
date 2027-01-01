package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	passwordMin = 8
	passwordMax = 256
)

func (s *Server) cookieHeader(r *request, value, extra string) {
	c := s.cfg.CookieName() + "=" + value + extra + "; Path=/; SameSite=lax"
	if !s.cfg.Dev {
		c += "; Secure"
	}
	r.header.Add("Set-Cookie", c)
}

func (s *Server) startSession(r *request, userID int64, passwordHash string) error {
	tok, err := security.NewSessionToken(s.cfg.SecretKey, userID, passwordHash, time.Now())
	if err == nil {
		s.cookieHeader(r, tok, "; HttpOnly; Max-Age="+strconv.Itoa(security.SessionDays*24*60*60))
	}
	return err
}

func null(v sql.NullString) any {
	if v.Valid {
		return v.String
	}
	return nil
}

func userOut(u *store.User) pyjson.Obj {
	return pyjson.Obj{{K: "id", V: u.ID}, {K: "email", V: u.Email}, {K: "role", V: u.Role}, {K: "app_limit", V: u.AppLimit},
		{K: "status", V: u.Status}, {K: "created_at", V: u.CreatedAt.JSON()}, {K: "must_change_password", V: u.MustChangePassword},
		{K: "timezone", V: null(u.Timezone)}, {K: "theme", V: u.Theme}, {K: "onboarding_dismissed", V: u.OnboardingDismissed}}
}

func (s *Server) register(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	email := m.Email("email")
	password, _ := m.Str("password", pyval.Str{Required: true, Min: passwordMin, Max: passwordMax})
	if ok, sent := m.Bool("accept_terms", true, false); sent && !ok {
		m.Refuse("accept_terms", "Accept the Privacy Policy and Acceptable Use to continue (send accept_terms: true).")
	}
	if err := m.Done(); err != nil {
		return nil, err
	}
	ctx := r.Context()
	if err := s.limit.CheckRegister(ctx, clientIP(r.Request)); err != nil {
		return nil, err
	}
	email = strings.ToLower(email)
	hash, err := security.HashPassword(password)
	if err != nil {
		return nil, err
	}
	var users int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&users); err != nil {
		return nil, err
	}
	limit := s.set.Int(ctx, "default_app_limit")
	id, err := s.db.CreateUser(ctx, email, hash, users == 0, limit)
	if users == 0 && store.IsIntegrity(err) { // lost the race to be the first user: an ordinary signup
		id, err = s.db.CreateUser(ctx, email, hash, false, limit)
	}
	if store.IsIntegrity(err) {
		// The address has an account. Answer exactly like a new signup, so nobody can find out: same body, and a
		// session cookie for user 0, who never exists.
		var top int64
		if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM users").Scan(&top); err != nil {
			return nil, err
		}
		s.db.Audit(ctx, nil, store.Cut(email, 255), "user.register_duplicate", "user", nil, "email already in use")
		if err := s.startSession(r, 0, ""); err != nil {
			return nil, err
		}
		now := store.Now()
		if s.db.Dialect == store.MySQL { // it keeps whole seconds, and a real signup shows what was stored
			now = store.At(now.Truncate(time.Second))
		}
		return &response{status: 201, value: userOut(&store.User{ID: top + 1, Email: email, Role: "user", AppLimit: limit,
			Status: "pending", CreatedAt: now, Theme: "dark"})}, nil
	}
	if err != nil {
		return nil, err
	}
	u, err := s.db.UserByID(ctx, id)
	if err != nil || u == nil {
		return nil, fmt.Errorf("reading the new account back: %w", err)
	}
	s.db.Audit(ctx, u, "", "user.register", "user", u.ID, "status="+u.Status)
	if err := s.startSession(r, u.ID, u.PasswordHash); err != nil {
		return nil, err
	}
	return &response{status: 201, value: userOut(u)}, nil
}

func (s *Server) login(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	email := m.Email("email")
	password, _ := m.Str("password", pyval.Str{Required: true})
	if err := m.Done(); err != nil {
		return nil, err
	}
	ctx, ip := r.Context(), clientIP(r.Request)
	if err := s.limit.CheckLogin(ctx, ip, email); err != nil {
		return nil, err
	}
	u, err := s.db.UserByEmail(ctx, strings.ToLower(email))
	if err != nil {
		return nil, err
	}
	// Always one bcrypt check, so the time taken doesn't say whether the account exists.
	missing := u == nil || u.Status == "deleted"
	hash := s.dummyHash
	if !missing {
		hash = u.PasswordHash
	}
	if ok := security.VerifyPassword(password, hash); missing || !ok {
		var target any
		if u != nil {
			target = u.ID
		}
		s.db.Audit(ctx, nil, store.Cut(strings.ToLower(email), 255), "login.failed", "user", target, "invalid credentials")
		return nil, fail(401, "Email or password is wrong. Try again, or ask an administrator to reset your password.")
	}
	s.limit.LoginPassed(ctx, ip, email)
	if u.Status == "rejected" { // said only after the password checked out, so it can't be used to probe emails
		s.db.Audit(ctx, nil, store.Cut(u.Email, 255), "login.rejected", "user", u.ID, "rejected user logged in")
		return nil, fail(403, "Your access request wasn't approved. Contact the platform administrator if you think this is a mistake.")
	}
	if err := s.startSession(r, u.ID, u.PasswordHash); err != nil {
		return nil, err
	}
	return &response{status: 200, value: userOut(u)}, nil
}

func (s *Server) logout(r *request) (*response, error) {
	s.cookieHeader(r, `""`, "; expires="+time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")+"; HttpOnly; Max-Age=0")
	r.header.Set("Clear-Site-Data", `"cache"`)
	r.header.Set("Content-Type", "application/json")
	return &response{status: 204}, nil
}

func (s *Server) me(r *request) (*response, error) {
	out, err := s.meOut(r)
	if err != nil {
		return nil, err
	}
	return conditional(r, out)
}

var etags = regexp.MustCompile(`(?:W/)?"[^"]*"`)

// conditional answers 304 when the caller already has this body (app/http_cache.py). The user id is part of the tag, so
// two users never share one.
func conditional(r *request, v any) (*response, error) {
	body, err := pyjson.Marshal(v, pyjson.ETagged)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(append([]byte(strconv.FormatInt(r.user.ID, 10)+"\x00"), body...))
	tag := `"` + hex.EncodeToString(h[:])[:32] + `"`
	r.header.Set("ETag", "W/"+tag)
	r.header.Set("Cache-Control", "private, no-cache")
	r.header.Set("Vary", "Cookie, Authorization")
	sent := r.Header.Get("If-None-Match")
	if strings.TrimSpace(sent) == "*" {
		return &response{status: 304}, nil
	}
	for _, t := range etags.FindAllString(sent, -1) {
		if strings.TrimPrefix(t, "W/") == tag {
			return &response{status: 304}, nil
		}
	}
	return &response{status: 200, raw: body}, nil
}

func (s *Server) meOut(r *request) (pyjson.Obj, error) {
	ctx, u := r.Context(), r.user
	if s.cfg.StorageProviderErr != nil {
		return nil, s.cfg.StorageProviderErr
	}
	engines, err := s.db.EnginesWithCapacity(ctx)
	if err != nil {
		return nil, err
	}
	get := func(k string) int { return s.set.Int(ctx, k) }
	maxApps := get("max_apps_per_user")
	if u.Admin() {
		maxApps = get("max_apps_per_admin")
	}
	// The new-app form's sliders: no admin override yet, so the maximum is the platform default.
	slider := func(ceiling, floor int) pyjson.Obj {
		return pyjson.Obj{{K: "value", V: ceiling}, {K: "owner", V: nil}, {K: "min", V: min(floor, ceiling)}, {K: "max", V: ceiling}}
	}
	cpu, mem, eph, bucket := get("default_cpu_limit_m"), get("default_mem_limit_mi"), get("default_ephemeral_mi"), get("default_storage_quota_mb")
	return append(userOut(u),
		pyjson.KV{K: "max_apps", V: maxApps},
		pyjson.KV{K: "app_limit_effective", V: s.appLimit(ctx, u)},
		pyjson.KV{K: "features", V: pyjson.Obj{{K: "databases", V: len(engines) > 0}, {K: "storage", V: s.cfg.StorageConfigured},
			{K: "volumes", V: s.cfg.VolumesEnabled}, {K: "kaisen", V: s.cfg.KaisenEnabled && s.set.Bool(ctx, "kaisen_enabled")}, {K: "db_engines", V: engines}}},
		pyjson.KV{K: "limits", V: pyjson.Obj{
			{K: "cpu_limit_m", V: cpu}, {K: "mem_limit_mi", V: mem},
			{K: "cpu_request_m", V: config.DefaultCPURequestM}, {K: "mem_request_mi", V: config.DefaultMemRequestMi},
			{K: "image_mb", V: get("default_image_size_mb")}, {K: "db_mb", V: get("default_db_quota_mb")}, {K: "bucket_mb", V: bucket},
			{K: "ephemeral_mi", V: eph}, {K: "egress_mbit", V: get("default_egress_mbit")},
			{K: "volume_max_gi", V: min(get("volume_max_gi"), get("override_volume_max_gi"))}, {K: "volume_default_gi", V: config.VolumeDefaultGi},
			{K: "volume_override_max_gi", V: get("override_volume_max_gi")}, {K: "volume_default_mount_path", V: config.VolumeDefaultMount},
			{K: "override", V: pyjson.Obj{{K: "cpu_min_m", V: config.CPUMinM}, {K: "cpu_max_m", V: get("cpu_limit_max_m")},
				{K: "mem_min_mi", V: config.MemMinMi}, {K: "mem_max_mi", V: get("mem_limit_max_mi")}}},
			{K: "owner_controls", V: pyjson.Obj{{K: "cpu_limit_m", V: slider(cpu, config.OwnerCPUMinM)}, {K: "mem_limit_mi", V: slider(mem, config.OwnerMemMinMi)},
				{K: "ephemeral_limit_mi", V: slider(eph, config.OwnerEphemeralMinMi)}, {K: "storage_quota_mb", V: slider(bucket, config.OwnerStorageMinMB)}}},
		}}), nil
}

// appLimit is how many active apps u may have in their personal project.
func (s *Server) appLimit(ctx context.Context, u *store.User) int {
	if u.Admin() {
		return min(max(u.AppLimit, s.set.Int(ctx, "admin_default_app_limit")), s.set.Int(ctx, "max_apps_per_admin"))
	}
	return min(u.AppLimit, s.set.Int(ctx, "max_apps_per_user"))
}

func (s *Server) updateMe(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	tz, tzSet := m.Str("timezone", pyval.Str{Nullable: true})
	if tzSet && !pyval.Timezone(tz) {
		m.Refuse("timezone", "Unknown timezone")
	}
	theme, themeSet := m.OneOf("theme", false, true, "dark", "light")
	dismissed, dismissedSet := m.Bool("onboarding_dismissed", false, true)
	if err := m.Done(func() string {
		switch {
		case m.Has("theme") && !themeSet:
			return "theme must be dark or light"
		case m.Has("onboarding_dismissed") && !dismissedSet:
			return "onboarding_dismissed must be true or false"
		}
		return ""
	}); err != nil {
		return nil, err
	}
	u := r.user
	if m.Has("timezone") {
		u.Timezone = sql.NullString{String: tz, Valid: tzSet}
	}
	if themeSet {
		u.Theme = theme
	}
	if dismissedSet {
		u.OnboardingDismissed = dismissed
	}
	if _, err := s.db.ExecContext(r.Context(), "UPDATE users SET timezone = ?, theme = ?, onboarding_dismissed = ? WHERE id = ?",
		u.Timezone, u.Theme, u.OnboardingDismissed, u.ID); err != nil {
		return nil, err
	}
	shown, flag := "None", "False" // the audit detail keeps Python's spelling (spec section 1)
	if u.Timezone.Valid {
		shown = u.Timezone.String
	}
	if u.OnboardingDismissed {
		flag = "True"
	}
	s.db.Audit(r.Context(), u, "", "user.update_profile", "user", u.ID, "timezone="+shown+" theme="+u.Theme+" onboarding_dismissed="+flag)
	out, err := s.meOut(r)
	return &response{status: 200, value: out}, err
}

func (s *Server) changePassword(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	current, _ := m.Str("current_password", pyval.Str{Required: true, Max: passwordMax})
	next, _ := m.Str("new_password", pyval.Str{Required: true, Min: passwordMin, Max: passwordMax})
	if err := m.Done(); err != nil {
		return nil, err
	}
	if !security.VerifyPassword(current, r.user.PasswordHash) {
		return nil, fail(400, "Your current password is wrong. Check it and try again.")
	}
	if next == current {
		return nil, fail(422, "Choose a new password that is different from your current one.")
	}
	hash, err := security.HashPassword(next)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(r.Context(), "UPDATE users SET password_hash = ?, must_change_password = FALSE WHERE id = ?", hash, r.user.ID); err != nil {
		return nil, err
	}
	s.db.Audit(r.Context(), r.user, "", "user.change_password", "user", r.user.ID, "")
	if !r.viaKey { // every other session of the account has ended; the one that asks goes on with a new cookie
		err = s.startSession(r, r.user.ID, hash)
	}
	return &response{status: 204}, err
}
