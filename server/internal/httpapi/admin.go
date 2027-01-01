package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

// pyStr formats a value like Python's str(), which is how audit details have always read.
func pyStr(v any) string {
	if b, ok := v.(bool); ok {
		if b {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

func randomToken(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// --- settings ---

func (s *Server) getSettings(r *request) (*response, error) {
	groups, err := s.set.Describe(r.Context(), s.cfg.AppDomain)
	return &response{status: 200, value: pyjson.Obj{{K: "groups", V: groups}}}, err
}

func (s *Server) putSettings(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	changes := m.Dict("settings")
	if err := m.Done(); err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return nil, fail(422, "No settings given.")
	}
	ctx := r.Context()
	before := map[string]any{}
	for _, kv := range changes {
		if settings.Known(kv.K) {
			before[kv.K] = s.set.Get(ctx, kv.K)
		}
	}
	errs, err := s.set.Update(ctx, changes, r.user.Email)
	if err != nil {
		return nil, err
	}
	if errs != nil {
		return nil, fail(422, strings.Join(errs, "; "))
	}
	for _, kv := range changes {
		detail := pyStr(before[kv.K]) + " -> " + pyStr(s.set.Get(ctx, kv.K))
		if kv.V == nil {
			detail += " (reset to default)"
		}
		s.db.Audit(ctx, r.user, "", "settings.update", "setting", kv.K, detail)
	}
	return s.getSettings(r)
}

// --- banner ---

const bannerText = "**Dev/test platform.** Sign up, and if your account is approved, a PicoPaaS platform admin will reach out. " +
	"No uptime guarantees; don't store personal data."

// bannerParts are where the banner's text is kept: a stored value has at most 255 characters. banner_title and banner_text
// are what was saved before the text was Markdown.
var bannerParts = []string{"banner_md_1", "banner_md_2"}

const bannerPart = 255

type banner struct {
	enabled     bool
	level, text string
}

func (s *Server) banner(ctx context.Context) banner {
	get := func(k, def string) string {
		if v, ok := s.set.Raw(ctx, k); ok {
			return v
		}
		return def
	}
	b := banner{get("banner_enabled", "1") == "1", get("banner_level", "warning"), get("banner_text", bannerText)}
	if _, ok := s.set.Raw(ctx, bannerParts[0]); ok {
		b.text = ""
		for _, k := range bannerParts {
			b.text += get(k, "")
		}
	} else if title := get("banner_title", ""); title != "" {
		b.text = pyval.Strip("**" + title + "** " + b.text)
	}
	if b.level != "info" {
		b.level = "warning"
	}
	return b
}

// snowing is December 24 through January 1, UTC, while the setting is on.
func snowing(on bool, now time.Time) bool {
	_, m, d := now.UTC().Date()
	return on && (m == time.December && d >= 24 || m == time.January && d == 1)
}

func (s *Server) bannerOut(ctx context.Context) pyjson.Obj {
	b := s.banner(ctx)
	return pyjson.Obj{{K: "enabled", V: b.enabled}, {K: "level", V: b.level}, {K: "text", V: b.text},
		{K: "abuse_contact", V: s.set.Str(ctx, "abuse_contact_email")}, {K: "snow", V: snowing(s.set.Bool(ctx, "holiday_snow"), time.Now())}}
}

func (s *Server) getBanner(r *request) (*response, error) {
	return &response{status: 200, value: s.bannerOut(r.Context())}, nil
}

// The app shows links to https:, http:, mailto: and its own pages only, whatever is stored. This is to tell the admin.
var bannerScript = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:javascript|vbscript)[\s\p{Z}]*:|(?:^|[^a-z0-9])data:[^\s\p{Z}]`)

func (s *Server) putBanner(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	next := banner{}
	next.enabled, _ = m.Bool("enabled", true, false)
	next.level, _ = m.OneOf("level", true, false, "info", "warning")
	if v, ok := m.Str("text", pyval.Str{Required: true, Max: config.BannerTextMax}); ok {
		next.text = pyval.Strip(strings.ReplaceAll(v, "\r\n", "\n"))
		switch {
		case strings.ContainsFunc(next.text, func(c rune) bool {
			return c != '\n' && !unicode.In(c, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs)
		}):
			m.Refuse("text", "can't contain control or invisible formatting characters")
		case bannerScript.MatchString(next.text):
			m.Refuse("text", "Links can only go to https://, http:// or mailto: addresses, or to a page here, such as /guide.")
		}
	}
	m.Str("abuse_contact", pyval.Str{Nullable: true}) // echoes of GET, accepted and ignored
	m.Bool("snow", false, true)
	if err := m.Done(func() string {
		if next.enabled && next.text == "" {
			return "text can't be empty while the banner is enabled"
		}
		return ""
	}); err != nil {
		return nil, err
	}
	ctx := r.Context()
	before := s.banner(ctx)
	on := "0"
	if next.enabled {
		on = "1"
	}
	rows := map[string]*string{"banner_enabled": &on, "banner_level": &next.level}
	rest := []rune(next.text)
	for _, k := range bannerParts {
		n := min(len(rest), bannerPart)
		part := string(rest[:n])
		rows[k], rest = &part, rest[n:]
	}
	if err := s.set.Save(ctx, rows, r.user.Email); err != nil {
		return nil, err
	}
	after, words := s.banner(ctx), "unchanged"
	if before.text != after.text {
		words = "changed"
	}
	s.db.Audit(ctx, r.user, "", "banner.update", "setting", "banner", fmt.Sprintf("enabled %s -> %s; level %s -> %s; text %s",
		pyStr(before.enabled), pyStr(after.enabled), before.level, after.level, words))
	return s.getBanner(r)
}

// --- first load ---

// bootstrap is /auth/me, /projects and /api/banner in one round trip. An account that isn't active has no projects here.
func (s *Server) bootstrap(r *request) (*response, error) {
	me, err := s.meOut(r)
	if err != nil {
		return nil, err
	}
	projects := []pyjson.Obj{}
	if r.user.Status == "active" {
		if projects, err = s.projectList(r); err != nil {
			return nil, err
		}
	}
	r.header.Set("Cache-Control", "no-store")
	return &response{status: 200, value: pyjson.Obj{{K: "me", V: me}, {K: "projects", V: projects}, {K: "banner", V: s.bannerOut(r.Context())}}}, nil
}

// --- break-glass admin reset (app/routers/root.py) ---

const rootActor = "root-management-key"

// checkRootKey runs before the body is read, so that nobody without the key can tell the route from an unknown path or
// get a 422 from it.
func (s *Server) checkRootKey(r *request) error {
	if s.cfg.RootKey == "" {
		return fail(404, "Not Found")
	}
	given := r.Header.Get("Authorization")
	if len(given) >= 7 && strings.EqualFold(given[:7], "bearer ") {
		given = given[7:]
	} else {
		given = ""
	}
	// equal-length digests, so the time taken says nothing about the key or its length
	a, b := sha256.Sum256([]byte(given)), sha256.Sum256([]byte(s.cfg.RootKey))
	if given != "" && subtle.ConstantTimeCompare(a[:], b[:]) == 1 {
		return nil
	}
	ip := clientIP(r.Request)
	if err := s.limit.RootKeyFailed(r.Context(), ip); err != nil { // past the cap, before another audit row is written
		return err
	}
	s.db.Audit(r.Context(), nil, rootActor, "root.auth_failed", nil, nil, "ip="+ip)
	return &Error{Status: 401, Detail: "The root management key is missing or wrong.", Header: map[string]string{"WWW-Authenticate": "Bearer"}}
}

func (s *Server) adminReset(r *request) (*response, error) {
	email, err := resetEmail(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	admins, err := s.db.ActiveAdmins(ctx)
	if err != nil {
		return nil, err
	}
	var user *store.User
	var emails []string
	for _, a := range admins {
		emails = append(emails, a.Email)
		if a.Email == email {
			user = a
		}
	}
	switch {
	case email != "" && user == nil:
		return nil, fail(404, "No active platform administrator has that email.")
	case user != nil:
	case len(admins) == 1:
		user = admins[0]
	case len(admins) == 0:
		return nil, fail(409, "There is no active platform administrator to reset. Use `python -m app.manage grant-admin <email>` inside an API pod.")
	default:
		return nil, fail(409, `There are several platform administrators. Send {"email": ...} with one of: `+strings.Join(emails, ", ")+".")
	}
	temp := randomToken(18)
	hash, err := security.HashPassword(temp)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE users SET password_hash = ?, must_change_password = TRUE WHERE id = ?", hash, user.ID); err != nil {
		return nil, err
	}
	s.limit.ClearLogin(ctx, user.Email)
	s.db.Audit(ctx, nil, rootActor, "user.reset_password", "user", user.ID, "via=root-key ip="+clientIP(r.Request))
	r.header.Set("Cache-Control", "no-store")
	return &response{status: 200, value: pyjson.Obj{{K: "email", V: user.Email}, {K: "temporary_password", V: temp}}}, nil
}

// resetEmail reads the optional body. Its 422 has only loc and msg: it must not echo the input.
func resetEmail(r *request) (string, error) {
	r.Header.Set("Content-Type", "application/json") // read whatever the client called it
	refuse := func(errs pyval.Errors) error {
		out := make([]pyjson.Obj, len(errs))
		for i, e := range errs {
			out[i] = pyjson.Obj{{K: "loc", V: e.Loc}, {K: "msg", V: e.Msg}}
		}
		return &Error{Status: 422, List: out}
	}
	err := r.readJSON(rootKey, nil)
	if errs, ok := err.(pyval.Errors); ok {
		if r.blank {
			return "", nil
		}
		msg, _ := errs[0].Ctx.Get("error")
		return "", refuse(pyval.Errors{{Loc: []any{"body"}, Msg: fmt.Sprintf("Invalid JSON: %v", msg)}})
	}
	if err != nil || !r.sent {
		return "", err
	}
	m, err := pyval.Body(r.body, true)
	if err != nil {
		return "", refuse(pyval.Errors{{Loc: []any{"body"}, Msg: "Input should be an object"}})
	}
	email, _ := m.Str("email", pyval.Str{Nullable: true, Max: 255})
	if errs, ok := m.Done().(pyval.Errors); ok {
		return "", refuse(errs)
	}
	return strings.ToLower(pyval.Strip(email)), nil
}
