package httpapi

import (
	"regexp"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

// guard names a dependency of app/dependencies.py. The rest of the table (spec section 4) comes with the routes using it.
type guard string

const (
	public      guard = ""
	currentUser guard = "get_current_user"     // any account that can log in, pending and suspended included
	activeUser  guard = "get_active_user"      // approved and not suspended
	sessionAuth guard = "require_session_auth" // active, on a web login: a leaked key can't mint or revoke keys
	sessionUser guard = "require_session_user" // the same rule for project membership

	platformAdmin guard = "require_platform_admin"
	adminSession  guard = "require_admin_session" // admin on a web login: views of platform internals
	adminAction   guard = "require_admin_action"  // admin on a web login: writes that change identity, privilege or policy
	adminStop     guard = "require_admin_stop"    // admin on a web login or with a full key: reversible stops, for emergencies
	rootKey       guard = "_require_root_key"     // the break-glass key, no account

	kaisenUser guard = "require_kaisen"        // an active user, while Kaisen is on
	kaisenOpen guard = "require_kaisen_public" // anybody, while Kaisen is on: previews fetch their code
)

// lastUsedEvery bounds writes: a busy key doesn't update its row on every request.
const lastUsedEvery = 5 * time.Minute

func gone(u *store.User) bool { return u == nil || u.Status == "deleted" || u.Status == "rejected" }

// resolve finds the caller: the session cookie first, else a bearer API key. No caller is not an error.
func (s *Server) resolve(r *request) error {
	ctx := r.Context()
	if tok := cookie(r.Request, s.cfg.CookieName()); tok != "" {
		if session, ok := security.ParseSessionToken(s.cfg.SecretKey, tok); ok {
			u, err := s.db.UserByID(ctx, session.UserID)
			if err != nil {
				return err
			}
			if !gone(u) && session.Current(s.cfg.SecretKey, u.PasswordHash) {
				r.user, r.scope = u, "full"
				return nil
			}
		}
	}
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	k, err := s.db.LiveKeyByHash(ctx, security.HashAPIKey(raw))
	if err != nil {
		return err
	}
	if k == nil {
		s.limit.RecordInvalidKey(ctx)
		return s.limit.CheckInvalidKeyIP(ctx, clientIP(r.Request))
	}
	if k.Disabled.Valid { // the kill switch: nobody, and not counted against any limit
		r.disabled = true
		return nil
	}
	if err := s.limit.CheckKeyBudget(ctx, k); err != nil {
		return err
	}
	if !k.LastUsedAt.Valid || time.Since(k.LastUsedAt.Time) > lastUsedEvery {
		if _, err := s.db.ExecContext(ctx, "UPDATE api_keys SET last_used_at = ? WHERE id = ?", store.Now(), k.ID); err != nil {
			return err
		}
	}
	u, err := s.db.UserByID(ctx, k.UserID)
	if err != nil || gone(u) {
		return err
	}
	r.user, r.viaKey, r.keyID, r.scope = u, true, k.ID, k.Scope
	if r.scope == "" {
		r.scope = "full"
	}
	return nil
}

var presignPath = regexp.MustCompile(`^(/api)?/apps/\d+/storage/presign/?$`)

func (s *Server) authorize(r *request, g guard) error {
	if g == kaisenUser || g == kaisenOpen {
		if !s.cfg.KaisenEnabled || !s.set.Bool(r.Context(), "kaisen_enabled") {
			return fail(404, noPage)
		}
		g = map[guard]guard{kaisenUser: activeUser, kaisenOpen: public}[g]
	}
	if g == public {
		return nil
	}
	if g == rootKey {
		return s.checkRootKey(r)
	}
	if err := s.resolve(r); err != nil {
		return err
	}
	switch {
	case r.user == nil && r.disabled:
		return fail(401, "This API key was disabled by a platform admin.")
	case r.user == nil:
		return fail(401, "You're logged out. Log in again, or check that your API key (PICOPAAS_TOKEN) is valid and not revoked.")
	case r.scope != "full" && !safeMethod(r.Method) && !presignPath.MatchString(r.URL.Path):
		return fail(403, "This API key is read-only. Create a full-access key to make changes.")
	}
	switch g {
	case currentUser:
		return nil
	case platformAdmin, adminSession, adminAction, adminStop: // a read-only key never gets here with a write
		switch {
		case !r.user.Admin() || r.user.Status != "active":
			return fail(403, "This needs administrator access.")
		case r.viaKey && g == adminSession:
			return fail(403, "This admin view can only be read from the web UI, not with an API key.")
		case r.viaKey && g == adminAction:
			return fail(403, "This admin action needs a web login, not an API key.")
		}
		return nil
	}
	switch r.user.Status {
	case "active":
	case "pending":
		return fail(403, "Your account is waiting for administrator approval. You'll be able to deploy once it's approved.")
	default:
		return fail(403, "Your account is suspended and your apps are stopped. Contact an administrator to restore it.")
	}
	switch g {
	case activeUser:
		return nil
	case sessionAuth:
		if r.viaKey {
			return fail(403, "API keys are managed from the web UI only; an API key can't create or revoke keys.")
		}
		return nil
	case sessionUser:
		if r.viaKey {
			return fail(403, "Managing project members needs a browser login, not an API key.")
		}
		return nil
	}
	return fail(403, "Forbidden") // an unknown guard lets nobody in
}
