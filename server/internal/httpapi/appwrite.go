package httpapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/domains"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/spec"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Creating and changing apps, from the form's JSON or from a YAML spec. Port of parts of app/routers/apps.py,
// app/routers/spec.py and app/volumes.py. The registry can take seconds to answer, so it is asked before any lock is taken;
// what a lock protects is checked again once it is held.

const (
	nameMax, imageMax, envKeyMax = 255, 512, 255

	appChanged = "Couldn't reserve a hostname for the app. Try again in a moment."
)

// envIn is one env var of a request.
type envIn struct {
	key, value string
	secret     bool
}

// volumeIn is a request for a volume. What isn't given stays as it is, or becomes the default.
type volumeIn struct {
	size  sql.NullInt64
	mount string
}

// --- reading a request ---

func readEnv(m *pyval.Model, nullable bool) (out []envIn, sent bool) {
	sent = m.List("env", nullable, func(m *pyval.Model) {
		var e envIn
		var ok bool
		if e.key, ok = m.Str("key", pyval.Str{Required: true, Max: envKeyMax}); ok {
			if err := spec.EnvKey(e.key); err != nil {
				m.Refuse("key", err.Error())
			}
		}
		if e.value, ok = m.Str("value", pyval.Str{Required: true}); ok {
			if err := spec.EnvSize(e.value); err != nil {
				m.Refuse("value", err.Error())
			}
		}
		e.secret, _ = m.Bool("is_secret", false, false)
		m.Bool("undecryptable", false, false) // the answer has it, and the form sends it back
		out = append(out, e)
	})
	return out, sent
}

func readVolume(m *pyval.Model, set *settings.Settings) *volumeIn {
	var v volumeIn
	if !m.Sub("volume", true, func(m *pyval.Model) {
		v.size.Int64, v.size.Valid = m.Int("size_gi", false, true, 1, set.Max("override_volume_max_gi"))
		if raw, ok := m.Str("mount_path", pyval.Str{Nullable: true, Max: spec.MountPathMax}); ok {
			var err error
			if v.mount, err = spec.MountPath(raw); err != nil {
				m.Refuse("mount_path", err.Error())
			}
		}
	}) {
		return nil
	}
	return &v
}

func readChoices(m *pyval.Model) resources.Changes {
	c := resources.Changes{}
	m.Sub("resources", true, func(m *pyval.Model) {
		for _, key := range resources.ChoiceKeys() {
			if n, valid, ok := m.StrictInt(key); ok {
				c[key] = sql.NullInt64{Int64: n, Valid: valid}
			}
		}
	})
	return c
}

func readHealthPath(m *pyval.Model, nullable bool) (string, bool) {
	p, ok := m.Str("health_check_path", pyval.Str{Nullable: nullable, Max: 255})
	if ok {
		if err := spec.CheckHealthPath(p); err != nil {
			m.Refuse("health_check_path", err.Error())
		}
	}
	return p, ok
}

func readTimeout(m *pyval.Model) (n sql.NullInt64) {
	n.Int64, n.Valid = m.Int("health_check_timeout_seconds", false, true, spec.HealthTimeoutMin, spec.HealthTimeoutMax)
	return n
}

// --- checks ---

// image is a checked image: the uid to run it as, the digest to run, and the login to save with it, if one was sent.
type image struct {
	uid    sql.NullInt64
	digest sql.NullString
	login  *store.RegistryLogin
}

// checkImage looks an image up and applies the platform's rules. a has the size limit; it may be a new app. sent is the login
// of the request, or nil for the one that the app has, if any.
func (s *Server) checkImage(ctx context.Context, ref string, a *store.App, sent *registry.Login) (*image, error) {
	info, login, err := s.readImage(ctx, ref, a, sent)
	if err != nil {
		return nil, err
	}
	uid, err := registry.Check(info, s.rules.Ceilings(ctx, a).ImageMB<<20)
	if err != nil {
		return nil, fail(422, err.Error())
	}
	return &image{uid, sql.NullString{String: info.Digest, Valid: info.Digest != ""}, login}, nil
}

func checkEnv(env []envIn, db, storage bool) error {
	seen := map[string]bool{}
	for _, e := range env {
		if seen[e.key] {
			return fail(422, e.key+" is listed twice. Env var names must be unique.")
		}
		seen[e.key] = true
		if err := spec.EnvValue(e.value, db, storage); err != nil {
			return fail(422, err.Error())
		}
	}
	return nil
}

// checkEngine refuses a PostgreSQL database on a platform without a server for it. The reconciler reports a full one.
func (s *Server) checkEngine(ctx context.Context, db bool, engine string) error {
	if !db || engine != "pg" {
		return nil
	}
	ok, err := s.db.EngineHasServer(ctx, engine)
	if err == nil && !ok {
		return fail(422, "PostgreSQL is not available. Contact your platform administrator.")
	}
	return err
}

// checkChoices refuses limits outside the app's range. inline puts each message under its field, as the form needs it.
func (s *Server) checkChoices(ctx context.Context, q store.Q, a *store.App, c resources.Changes, inline bool) error {
	used := 0
	if c["storage_quota_mb"].Valid && a.ID != 0 {
		var err error
		if used, err = store.Count(ctx, q, "SELECT COALESCE(MAX(size_bytes), 0) FROM app_storage WHERE app_id = ?", a.ID); err != nil {
			return err
		}
	}
	problems := s.rules.Check(ctx, a, c, int64(used))
	if len(problems) == 0 {
		return nil
	}
	if inline {
		e := &Error{Status: 422}
		for _, p := range problems {
			e.List = append(e.List, pyjson.Obj{{K: "loc", V: []any{"body", "resources", p.Key}}, {K: "msg", V: p.Message}, {K: "type", V: "value_error"}})
		}
		return e
	}
	all := make([]string, len(problems))
	for i, p := range problems {
		all[i] = p.Message
	}
	return fail(422, "resources: "+strings.Join(all, " "))
}

// checkChoiceRate limits how often an owner changes an app's limits, because each change restarts it. Sending the same
// values again doesn't count, and neither does what an administrator sets (their audit lines name db_quota_mb).
func (s *Server) checkChoiceRate(ctx context.Context, q store.Q, a *store.App, c resources.Changes) error {
	next := *a
	s.rules.Apply(ctx, &next, c)
	if resources.ChoiceText(&next) == resources.ChoiceText(a) {
		return nil
	}
	n, err := store.Count(ctx, q, "SELECT COUNT(*) FROM audit_log WHERE action = 'app.resources' AND target_type = 'app' AND target_id = ? AND at >= ? "+
		"AND detail NOT LIKE '%db_quota_mb%'", fmt.Sprint(a.ID), store.At(time.Now().UTC().Add(-time.Hour)))
	if err == nil && n >= s.cfg.OwnerChangesPerHour {
		return &Error{Status: 429, Detail: "This app's resources were changed too often in the last hour. Try again later.", Header: map[string]string{"Retry-After": "600"}}
	}
	return err
}

// setVolume gives an app a volume or grows the one it has; it never shrinks one. For an app without a volume, the caller
// holds the volumes lock.
func (s *Server) setVolume(ctx context.Context, tx *store.Tx, a *store.App, v *volumeIn) error {
	if !s.cfg.VolumesEnabled {
		return fail(422, "Persistent volumes aren't enabled on this platform.")
	}
	most := int64(min(s.set.Int(ctx, "volume_max_gi"), s.set.Int(ctx, "override_volume_max_gi")))
	size := v.size.Int64
	if !v.size.Valid {
		if size = a.VolumeGi.Int64; size == 0 {
			size = config.VolumeDefaultGi
		}
	}
	if size > max(most, a.VolumeGi.Int64) {
		return fail(422, fmt.Sprintf("Volume size can be at most %d GiB. Ask an administrator for more.", most))
	}
	if !a.VolumeGi.Valid {
		if a.Replicas > 1 {
			return fail(409, "An app with a persistent volume runs exactly one copy (the volume can only be attached to one pod). Ask an administrator to set its replicas to 1 first.")
		}
		n, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM apps WHERE deleted_at IS NULL AND volume_size_gi IS NOT NULL")
		if err != nil {
			return err
		}
		if n >= s.set.Int(ctx, "volumes_max_total") {
			return fail(409, "The platform has no persistent volume capacity left right now. Try again later or ask an administrator.")
		}
		a.VolumePhase = sql.NullString{}
	}
	a.VolumeGi = sql.NullInt64{Int64: max(size, a.VolumeGi.Int64), Valid: true}
	if v.mount != "" {
		a.VolumeMount = sql.NullString{String: v.mount, Valid: true}
	} else if a.VolumeMount.String == "" {
		a.VolumeMount = sql.NullString{String: config.VolumeDefaultMount, Valid: true}
	}
	return nil
}

func sameVolume(a, b *store.App) bool {
	return a.VolumeGi == b.VolumeGi && a.VolumeMount == b.VolumeMount
}

// --- env vars ---

// seal encrypts env vars for storage. A secret the client only knows as the mask keeps the value it has.
func (s *Server) seal(env []envIn, keep func(envIn) (token string, ok bool)) ([]store.EnvVar, error) {
	out := make([]store.EnvVar, len(env))
	for i, e := range env {
		token, kept := keep(e)
		if !kept {
			var err error
			if token, err = s.secrets.Encrypt(e.value); err != nil {
				return nil, err
			}
		}
		out[i] = store.EnvVar{Key: e.key, Token: token, Secret: e.secret}
	}
	return out, nil
}

func fresh(envIn) (string, bool) { return "", false }

type envValue struct {
	plain       string
	bad, secret bool
}

// opened decrypts env vars to compare them; two that can't be read are the same.
func (s *Server) opened(env []store.EnvVar) map[string]envValue {
	out := make(map[string]envValue, len(env))
	for _, e := range env {
		plain, err := s.secrets.Decrypt(e.Token)
		if err != nil || !utf8.ValidString(plain) {
			out[e.Key] = envValue{"", true, e.Secret}
			continue
		}
		out[e.Key] = envValue{plain, false, e.Secret}
	}
	return out
}

func secretTokens(env []store.EnvVar) map[string]string {
	out := map[string]string{}
	for _, e := range env {
		if e.Secret {
			out[e.Key] = e.Token
		}
	}
	return out
}

func envOf(ctx context.Context, q store.Q, id int64) ([]store.EnvVar, error) {
	rows, err := store.Env(ctx, q, id)
	out := make([]store.EnvVar, len(rows))
	for i, e := range rows {
		out[i] = *e
	}
	return out, err
}

// setEnv replaces an app's env vars and reports whether that changes anything for it.
func (s *Server) setEnv(ctx context.Context, tx *store.Tx, id int64, old []store.EnvVar, env []envIn, keep func(envIn) (string, bool)) (changed bool, err error) {
	sealed, err := s.seal(env, keep)
	if err != nil {
		return false, err
	}
	return !maps.Equal(s.opened(old), s.opened(sealed)), store.ReplaceEnv(ctx, tx, id, sealed)
}

// --- creating ---

const hostnameTries = 50

func (s *Server) freeHostname(ctx context.Context, q store.Q) (string, error) {
	for range hostnameTries {
		name := domains.Hostname()
		n, err := store.Count(ctx, q, "SELECT COUNT(*) FROM apps WHERE hostname = ? OR platform_subdomain = ?", name, name)
		if err != nil || n == 0 {
			return name, err
		}
	}
	return "", errors.New("no free hostname found")
}

// draft is an app that is about to be created.
type draft struct {
	store.App
	volume  *volumeIn
	choices resources.Changes
	inline  bool // how checkChoices reports
	login   *store.RegistryLogin
	env     []envIn
}

// create inserts the app, once its project has room and still has no app that clash finds.
func (s *Server) create(r *request, p *store.Project, d *draft, clash func(*store.Tx) error) error {
	ctx := r.Context()
	err := s.roomForApp(r, p, d.volume != nil, func(tx *store.Tx) error {
		if err := clash(tx); err != nil {
			return err
		}
		return s.add(ctx, tx, p.ID, r.user.ID, d)
	})
	if store.IsIntegrity(err) {
		return fail(409, appChanged)
	}
	return err
}

// add stores a new app. The caller holds the project's lock, and the platform's for a volume.
func (s *Server) add(ctx context.Context, tx *store.Tx, project, owner int64, d *draft) error {
	env, err := s.seal(d.env, fresh)
	if err != nil {
		return err
	}
	d.OwnerID, d.ProjectID = owner, sql.NullInt64{Int64: project, Valid: true}
	if d.Hostname, err = s.freeHostname(ctx, tx); err != nil {
		return err
	}
	if d.volume != nil {
		if err := s.setVolume(ctx, tx, &d.App, d.volume); err != nil {
			return err
		}
	}
	if err := s.checkChoices(ctx, tx, &d.App, d.choices, d.inline); err != nil {
		return err
	}
	s.rules.Apply(ctx, &d.App, d.choices)
	if err := s.db.CreateApp(ctx, tx, &d.App, env); err != nil || d.login == nil {
		return err
	}
	_, err = s.keepLogin(ctx, tx, &d.App, d.login)
	return err
}

func (d *draft) setImage(i *image) {
	d.RunAs, d.Digest, d.login = i.uid, i.digest, i.login
	if i.digest.Valid {
		d.ImageCheckedAt = store.Now()
	}
}

// targetProject is where a new app goes: the project asked for, or the caller's personal one.
func (s *Server) targetProject(r *request, id int64, asked bool) (*store.Project, error) {
	if asked {
		m, err := s.project(r, id, access{})
		if err != nil {
			return nil, err
		}
		return &m.Project, nil
	}
	p, err := s.db.Personal(r.Context(), r.user.ID)
	if err != nil {
		return nil, err
	}
	return p, r.writable(p, true)
}

func (s *Server) createApp(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	d := draft{inline: true}
	d.Name, _ = m.Str("name", pyval.Str{Required: true, Min: 1, Max: nameMax})
	d.Image, _ = m.Str("image", pyval.Str{Required: true, Min: 1, Max: imageMax})
	d.Port, _ = m.Int("port", true, false, spec.PortMin, spec.PortMax)
	d.WantDB, _ = m.Bool("want_db", false, false)
	if d.Engine, _ = m.OneOf("db_engine", false, false, "mysql", "pg"); d.Engine == "" {
		d.Engine = "mysql"
	}
	d.WantStorage, _ = m.Bool("want_storage", false, false)
	d.SensitivePaths, _ = m.Bool("allow_sensitive_paths", false, false)
	d.env, _ = readEnv(m, false)
	d.HealthCheck, _ = m.Bool("health_check_enabled", false, false)
	if d.HealthPath, _ = readHealthPath(m, false); d.HealthPath == "" {
		d.HealthPath = spec.HealthPath
	}
	d.HealthTimeout = readTimeout(m)
	auto, sent := m.Bool("auto_update", false, false)
	d.AutoUpdate = auto || !sent
	d.volume = readVolume(m, s.set)
	d.choices = readChoices(m)
	project, asked := m.ID("project_id", false, true)
	login := readLogin(m)
	if err := m.Done(); err != nil {
		return nil, err
	}

	ctx := s.set.Hold(r.Context())
	r.Request = r.WithContext(ctx)
	p, err := s.targetProject(r, project, asked)
	if err != nil {
		return nil, err
	}
	if err := s.checkRoom(ctx, s.db, p); err != nil { // now, so that nobody waits for a registry only to hear this
		return nil, err
	}
	if err := s.checkEngine(ctx, d.WantDB, d.Engine); err != nil {
		return nil, err
	}
	if err := s.loginRate(ctx, r, login); err != nil {
		return nil, err
	}
	img, err := s.checkImage(ctx, d.Image, &store.App{}, login)
	if err != nil {
		return nil, err
	}
	d.setImage(img)
	if err := checkEnv(d.env, d.WantDB, d.WantStorage); err != nil {
		return nil, err
	}
	if err := s.create(r, p, &d, func(*store.Tx) error { return nil }); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.create", "app", d.ID, fmt.Sprintf("name=%s project=%d", d.Name, p.ID))
	s.auditLogin(ctx, r, d.ID, img.login)
	out, err := s.appNow(ctx, d.ID)
	return &response{status: 201, value: out}, err
}

// --- changing ---

// changeApp runs fn on an app that nobody else can change meanwhile, and saves what fn made of it. restart reports that the
// app has to be rendered again. volume says that fn may give the app its first volume.
func (s *Server) changeApp(ctx context.Context, id int64, volume bool, fn func(*store.Tx, *store.App) (restart bool, err error)) error {
	return s.db.Locked(ctx, store.Locks{Platform: volume, App: id}, func(tx *store.Tx) error {
		a, err := store.FindApp(ctx, tx, "id = ?", id)
		if err != nil {
			return err
		}
		if a == nil {
			return fail(404, noApp)
		}
		if a.Status == "suspended" {
			return fail(403, appSuspended)
		}
		restart, err := fn(tx, a)
		if err != nil {
			return err
		}
		return store.SaveApp(ctx, tx, a, restart)
	})
}

// choose applies an owner's limits and returns the audit log's line about them, or "". quota reports another storage limit.
func (s *Server) choose(ctx context.Context, a *store.App, c resources.Changes) (restarts, quota bool, line string) {
	old := resources.ChoiceText(a)
	restarts, quota = s.rules.Apply(ctx, a, c)
	if now := resources.ChoiceText(a); now != old {
		line = old + " -> " + now
	}
	return restarts, quota, line
}

// enforce checks an app's data against its new limits now, so nobody waits for the next round to write again. That round
// makes up for a check that fails.
func (s *Server) enforce(ctx context.Context, id int64) {
	if err := s.work.CheckApp(ctx, id); err != nil {
		slog.Warn("checking an app's new limits failed", "app", id, "err", err)
	}
}

func (s *Server) updateApp(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	var fns []func(*store.App) (restart bool) // what the body changes in the row
	var imageRef string
	var env []envIn
	var envSent, volumeSent bool
	var volume *volumeIn
	var login *registry.Login
	choices := resources.Changes{}
	if e2 == nil {
		if v, ok := m.Str("name", pyval.Str{Nullable: true, Min: 1, Max: nameMax}); ok {
			fns = append(fns, func(a *store.App) bool { a.Name = v; return false })
		}
		imageRef, _ = m.Str("image", pyval.Str{Nullable: true, Min: 1, Max: imageMax})
		if v, ok := m.Int("port", false, true, spec.PortMin, spec.PortMax); ok {
			fns = append(fns, setter(v, func(a *store.App) *int64 { return &a.Port }))
		}
		env, envSent = readEnv(m, true)
		if v, ok := m.Bool("health_check_enabled", false, true); ok {
			fns = append(fns, setter(v, func(a *store.App) *bool { return &a.HealthCheck }))
		}
		if v, ok := readHealthPath(m, true); ok {
			fns = append(fns, setter(v, func(a *store.App) *string { return &a.HealthPath }))
		}
		if v := readTimeout(m); m.Has("health_check_timeout_seconds") {
			fns = append(fns, func(a *store.App) bool {
				if !v.Valid && !a.HealthCheck { // the form sends null while the check is off
					return false
				}
				return setter(v, func(a *store.App) *sql.NullInt64 { return &a.HealthTimeout })(a)
			})
		}
		if v, ok := m.Bool("auto_update", false, true); ok {
			fns = append(fns, func(a *store.App) bool { a.AutoUpdate = v; return false })
		}
		if v, ok := m.Bool("allow_sensitive_paths", false, true); ok {
			fns = append(fns, setter(v, func(a *store.App) *bool { return &a.SensitivePaths }))
		}
		volume, volumeSent = readVolume(m, s.set), m.Has("volume")
		choices = readChoices(m)
		if login = readLogin(m); login != nil && imageRef == "" {
			m.Refuse("registry_login", "Send the image that this login is for.")
		}
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}

	ctx := s.set.Hold(r.Context())
	r.Request = r.WithContext(ctx)
	was, err := s.runningApp(r, id)
	if err != nil {
		return nil, err
	}
	if err := s.checkChoices(ctx, s.db, was, choices, true); err != nil {
		return nil, err
	}
	if err := s.checkChoiceRate(ctx, s.db, was, choices); err != nil {
		return nil, err
	}
	// The form sends everything back. The same image again is no deployment: a tag that has moved is auto_update's business.
	var img *image
	if err := s.loginRate(ctx, r, login); err != nil {
		return nil, err
	}
	if imageRef != "" && (imageRef != was.Image || login != nil) {
		if img, err = s.checkImage(ctx, imageRef, was, login); err != nil {
			return nil, err
		}
	}
	if volumeSent && volume == nil {
		return nil, fail(422, "A persistent volume can't be detached. Delete the app to remove its data.")
	}
	var line string
	var quota bool
	if err := s.changeApp(ctx, id, volume != nil, func(tx *store.Tx, a *store.App) (restart bool, err error) {
		if err := s.checkChoices(ctx, tx, a, choices, true); err != nil {
			return false, err
		}
		if img != nil && img.login != nil {
			if restart, err = s.keepLogin(ctx, tx, a, img.login); err != nil {
				return false, err
			}
		}
		left := false // an app that moved out of Kaisen gets an image of its own
		if img != nil && imageRef != was.Image {
			restart = true
			left = !a.BuildID.Valid && kaisen.OnRuntime(s.cfg, a.Image) && !kaisen.OnRuntime(s.cfg, imageRef)
			a.Image, a.RunAs, a.Digest = imageRef, img.uid, img.digest
			a.UpdateError, a.Rejected = sql.NullString{}, sql.NullString{} // asked for by name, so an earlier failure doesn't count
			if img.digest.Valid {
				a.ImageCheckedAt = store.Now()
			}
		}
		if volume != nil {
			old := *a
			if err := s.setVolume(ctx, tx, a, volume); err != nil {
				return false, err
			}
			restart = restart || !sameVolume(&old, a)
		}
		for _, fn := range fns {
			restart = fn(a) || restart
		}
		if envSent {
			if err := checkEnv(env, a.WantDB, a.WantStorage); err != nil {
				return false, err
			}
			old, err := envOf(ctx, tx, id)
			if err != nil {
				return false, err
			}
			tokens := secretTokens(old)
			changed, err := s.setEnv(ctx, tx, id, old, env, func(e envIn) (string, bool) {
				token, ok := tokens[e.key]
				return token, ok && e.secret && e.value == masked
			})
			if err != nil {
				return false, err
			}
			restart = restart || changed
		}
		if left {
			if err := kaisen.LeaveRuntime(ctx, tx, id); err != nil {
				return false, err
			}
		}
		var more bool
		more, quota, line = s.choose(ctx, a, choices)
		return restart || more, nil
	}); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "app.update", "app", id, "")
	if img != nil {
		s.auditLogin(ctx, r, id, img.login)
	}
	if line != "" {
		s.db.Audit(ctx, r.user, "", "app.resources", "app", id, line)
	}
	if quota {
		s.enforce(ctx, id)
	}
	return s.changedApp(ctx, id)
}

// setter changes a field that is part of the running app, and reports whether it was different.
func setter[T comparable](v T, of func(*store.App) *T) func(*store.App) bool {
	return func(a *store.App) bool {
		p := of(a)
		old := *p
		*p = v
		return old != v
	}
}

// --- specs ---

// specProject finds the project a spec names. An unknown slug and someone else's look the same.
func (s *Server) specProject(r *request, slug string) (*store.Project, error) {
	if slug == "" || slug == "personal" {
		return s.targetProject(r, 0, false)
	}
	ctx := r.Context()
	ps, err := store.Projects(ctx, s.db, "JOIN project_members m ON m.project_id = p.id WHERE p.slug = ? AND m.user_id = ? AND p.deleted_at IS NULL", slug, r.user.ID)
	if err != nil {
		return nil, err
	}
	if len(ps) == 0 {
		return nil, fail(404, "We can't find a project with the slug "+slug+". Check `picopaas projects`.")
	}
	return s.targetProject(r, ps[0].ID, true)
}

// keepsData refuses a spec that would take an existing app's data away.
func keepsData(a *store.App, sp *spec.Spec) error {
	const drop = " from an existing app. Delete and recreate the app if you really want to drop it (this destroys the data)."
	switch {
	case a.WantDB && !sp.DB, a.WantStorage && !sp.Storage:
		return fail(422, "A spec can't remove a database or storage bucket"+drop)
	case a.VolumeGi.Valid && sp.Volume == nil:
		return fail(422, "A spec can't remove a persistent volume from an existing app. Keep resources.volume in the spec, or delete and recreate the app if you really want to drop it (this destroys the data).")
	case a.WantDB && sp.DB && a.Engine != sp.Engine:
		return fail(422, "A spec can't change the database engine of an existing app. Delete and recreate the app if you really want to switch (this destroys the data).")
	}
	return nil
}

// specEnv lists the env vars and secrets of a spec, with the secrets' values from the request.
func specEnv(sp *spec.Spec, secrets map[string]string) ([]envIn, error) {
	var out []envIn
	for _, e := range sp.Env {
		out = append(out, envIn{key: e.Key, value: e.Value})
	}
	for _, name := range sp.Secrets {
		value, ok := secrets[name]
		if !ok {
			value = masked
		}
		out = append(out, envIn{name, value, true})
	}
	for _, e := range out {
		var wrong []string
		if utf8.RuneCountInString(e.key) > envKeyMax {
			wrong = append(wrong, fmt.Sprintf("String should have at most %d characters", envKeyMax))
		} else if err := spec.EnvKey(e.key); err != nil {
			wrong = append(wrong, err.Error())
		}
		if err := spec.EnvSize(e.value); err != nil {
			wrong = append(wrong, err.Error())
		}
		if len(wrong) > 0 {
			return nil, fail(422, strings.Join(wrong, "; "))
		}
	}
	return out, nil
}

func (s *Server) deploySpec(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	text, _ := m.Str("spec", pyval.Str{Required: true, Max: spec.MaxBytes})
	secrets := m.StrMap("secrets")
	asked, _ := m.Str("project", pyval.Str{Nullable: true, Min: 1, Max: 80})
	login := readLogin(m)
	if err := m.Done(); err != nil {
		return nil, err
	}
	sp, err := spec.Parse(text, s.set.Max("override_volume_max_gi"))
	if err != nil {
		return nil, fail(422, err.Error())
	}
	var extra []string
	for name := range secrets {
		if !slices.Contains(sp.Secrets, name) {
			extra = append(extra, name)
		}
	}
	if len(extra) > 0 {
		slices.Sort(extra)
		return nil, fail(422, "You provided values for "+strings.Join(extra, ", ")+", but they aren't declared under secrets: in the spec. Add them there or remove the values.")
	}
	if sp.Project != "" && asked != "" && sp.Project != asked {
		return nil, fail(422, "The spec says project: "+sp.Project+" but the request asks for "+asked+". Use one of them.")
	}
	if sp.Project != "" {
		asked = sp.Project
	}

	ctx := s.set.Hold(r.Context())
	r.Request = r.WithContext(ctx)
	p, err := s.specProject(r, asked)
	if err != nil {
		return nil, err
	}
	const byName = "project_id = ? AND name = ? ORDER BY id"
	was, err := store.FindApp(ctx, s.db, byName, p.ID, sp.Name)
	if err != nil {
		return nil, err
	}
	created := was == nil
	stored := map[string]string{}
	if created {
		was = &store.App{}
	} else {
		if was.Status == "suspended" {
			return nil, fail(403, appSuspended)
		}
		if err := keepsData(was, sp); err != nil {
			return nil, err
		}
		env, err := envOf(ctx, s.db, was.ID)
		if err != nil {
			return nil, err
		}
		stored = secretTokens(env)
	}
	if !was.WantDB {
		if err := s.checkEngine(ctx, sp.DB, sp.Engine); err != nil {
			return nil, err
		}
	}
	if err := haveSecrets(sp, secrets, stored); err != nil {
		return nil, err
	}
	env, err := specEnv(sp, secrets)
	if err != nil {
		return nil, err
	}
	if created {
		if err := s.checkRoom(ctx, s.db, p); err != nil {
			return nil, err
		}
	}
	if err := s.loginRate(ctx, r, login); err != nil {
		return nil, err
	}
	img, err := s.checkImage(ctx, sp.Image, was, login)
	if err != nil {
		return nil, err
	}
	if err := checkEnv(env, sp.DB, sp.Storage); err != nil {
		return nil, err
	}
	todo := &specChange{spec: sp, secrets: secrets, env: env, image: img}
	id, action := was.ID, "app.update"
	if created {
		d := todo.draft()
		if err := s.create(r, p, d, func(tx *store.Tx) error {
			a, err := store.FindApp(ctx, tx, byName, p.ID, sp.Name)
			if err == nil && a != nil { // the same spec twice at once must not make two apps
				return fail(409, "Another deployment has just created this app. Try again.")
			}
			return err
		}); err != nil {
			return nil, err
		}
		id, action = d.ID, "app.create"
	} else if err := s.changeApp(ctx, id, sp.Volume != nil, func(tx *store.Tx, a *store.App) (bool, error) { return s.applySpec(ctx, tx, a, todo) }); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", action, "app", id, "name="+sp.Name+" via=spec")
	s.auditLogin(ctx, r, id, img.login)
	if todo.line != "" {
		s.db.Audit(ctx, r.user, "", "app.resources", "app", id, todo.line)
	}
	out, err := s.appNow(ctx, id)
	return &response{status: 200, value: append(out, pyjson.KV{K: "created", V: created})}, err
}

// specChange is a spec that is about to be applied, with what was found out about it.
type specChange struct {
	spec    *spec.Spec
	secrets map[string]string // the values that came along
	env     []envIn
	image   *image
	line    string // for the audit log
}

func (c *specChange) volume() *volumeIn {
	if c.spec.Volume == nil {
		return nil
	}
	return &volumeIn{sql.NullInt64{Int64: c.spec.Volume.SizeGi, Valid: true}, c.spec.Volume.Mount}
}

// write puts the spec into the app's row and reports whether that changes the running app.
func (c *specChange) write(a *store.App) bool {
	old, sp := *a, c.spec
	a.Image, a.Digest, a.RunAs, a.Port, a.WantDB, a.Engine, a.WantStorage = sp.Image, c.image.digest, c.image.uid, sp.Port, sp.DB, sp.Engine, sp.Storage
	a.SensitivePaths, a.HealthCheck, a.HealthPath, a.HealthTimeout = sp.SensitivePaths, sp.Health, sp.HealthPath, sp.HealthTimeout
	changed := old != *a
	a.UpdateError = sql.NullString{}
	return changed
}

func (c *specChange) draft() *draft {
	d := &draft{volume: c.volume(), choices: c.spec.Owner, env: c.env}
	c.write(&d.App)
	d.setImage(c.image)
	d.Name, d.AutoUpdate = c.spec.Name, true
	return d
}

// applySpec changes an app that the caller has locked, and reports whether it has to be rendered again.
func (s *Server) applySpec(ctx context.Context, tx *store.Tx, a *store.App, c *specChange) (bool, error) {
	sp := c.spec
	if err := keepsData(a, sp); err != nil {
		return false, err
	}
	old := *a
	if v := c.volume(); v != nil {
		if err := s.setVolume(ctx, tx, a, v); err != nil {
			return false, err
		}
	}
	restart := c.write(a) || !sameVolume(&old, a)
	if c.image.login != nil {
		first, err := s.keepLogin(ctx, tx, a, c.image.login)
		if err != nil {
			return false, err
		}
		restart = restart || first
	}
	if err := s.checkChoices(ctx, tx, a, sp.Owner, false); err != nil {
		return false, err
	}
	if err := s.checkChoiceRate(ctx, tx, a, sp.Owner); err != nil {
		return false, err
	}
	more, _, line := s.choose(ctx, a, sp.Owner)
	c.line = line
	before, err := envOf(ctx, tx, a.ID)
	if err != nil {
		return false, err
	}
	tokens := secretTokens(before)
	if err := haveSecrets(sp, c.secrets, tokens); err != nil {
		return false, err
	}
	changed, err := s.setEnv(ctx, tx, a.ID, before, c.env, func(e envIn) (string, bool) {
		_, given := c.secrets[e.key]
		return tokens[e.key], e.secret && !given
	})
	return restart || more || changed, err
}

// haveSecrets checks that every secret of a spec has a value, in the request or from an earlier deployment.
func haveSecrets(sp *spec.Spec, given, stored map[string]string) error {
	var missing []string
	for _, name := range sp.Secrets {
		_, a := given[name]
		_, b := stored[name]
		if !a && !b {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fail(422, "Missing values for these secrets: "+strings.Join(missing, ", ")+". Pass --secret NAME=value (CLI) or fill them in the secrets box (YAML tab).")
	}
	return nil
}
