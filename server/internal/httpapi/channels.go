package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/seaburr/picopaas/server/internal/notify"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Notification channels and deploy hooks. Port of app/routers/notifications.py, app/routers/hooks.py and app/deploy_hook.py.

var channelKind = regexp.MustCompile("^(slack|discord|webhook)$")

// channelOut shows only the host of a channel's address. secret is sent once, in the answer that made it.
func channelOut(c *store.Channel, secret string) pyjson.Obj {
	return pyjson.Obj{{K: "id", V: c.ID}, {K: "kind", V: c.Kind}, {K: "name", V: c.Name}, {K: "url_masked", V: "https://" + c.Host + "/..."}, {K: "events", V: []string(c.Events)},
		{K: "enabled", V: c.Enabled}, {K: "last_status", V: null(c.Status)}, {K: "last_error", V: null(c.Error)}, {K: "last_attempt_at", V: c.Tried.JSON()},
		{K: "last_success_at", V: c.Sent.JSON()}, {K: "created_at", V: c.CreatedAt.JSON()}, {K: "signing_secret", V: orNull(secret)}}
}

// channelsApp finds an app for changes to its channels.
func (s *Server) channelsApp(r *request, id int64) (*store.App, error) {
	a, err := s.managed(r, id)
	if err == nil && a.Status == "suspended" {
		return nil, suspendedSo("its notifications can't be changed.")
	}
	return a, err
}

func (s *Server) channel(ctx context.Context, app, id int64) (*store.Channel, error) {
	c, err := store.FindChannel(ctx, s.db, id)
	if err == nil && (c == nil || c.AppID != app) {
		return nil, fail(404, "Notification channel not found.")
	}
	return c, err
}

// onChannel finds an app and one of its channels, for the actions without a body. active refuses a suspended app.
func onChannel(active bool, fn func(*Server, *request, *store.App, *store.Channel) (*response, error)) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		id, e1 := r.id("app_id")
		channel, e2 := r.id("channel_id")
		if err := pyval.Join(e1, e2); err != nil {
			return nil, err
		}
		find := s.managed
		if active {
			find = s.channelsApp
		}
		a, err := find(r, id)
		if err != nil {
			return nil, err
		}
		c, err := s.channel(r.Context(), a.ID, channel)
		if err != nil {
			return nil, err
		}
		return fn(s, r, a, c)
	}
}

// checkEvents puts events in the order of the page, each once.
func checkEvents(events []string) ([]string, error) {
	for _, e := range events {
		if _, ok := notify.Titles.Get(e); !ok {
			return nil, fail(422, "Unknown event: "+store.Cut(e, 40))
		}
	}
	var out []string
	for _, t := range notify.Titles {
		if slices.Contains(events, t.K) {
			out = append(out, t.K)
		}
	}
	return out, nil
}

// setURL checks a channel's address and encrypts it.
func (s *Server) setURL(ctx context.Context, c *store.Channel, address string) (err error) {
	address = pyval.Strip(address)
	if c.Host, err = notify.Host(ctx, c.Kind, address, s.work.Notify.Resolve); err != nil {
		return fail(422, err.Error())
	}
	c.URL, err = s.secrets.Encrypt(address)
	return err
}

func (s *Server) listChannels(r *request, a *store.App) (*response, error) {
	channels, err := store.Channels(r.Context(), s.db, a.ID)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(channels))
	for i, c := range channels {
		out[i] = channelOut(c, "")
	}
	return &response{status: 200, value: pyjson.Obj{{K: "channels", V: out}, {K: "events", V: notify.Titles}, {K: "max_channels", V: s.cfg.NotifyMaxChannels}}}, nil
}

func (s *Server) createChannel(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	m, e2 := pyval.Body(r.body, r.sent)
	c := &store.Channel{}
	var address string
	var events []string
	if e2 == nil {
		var ok bool
		c.Kind, _ = m.Str("kind", pyval.Str{Required: true, Pattern: channelKind})
		c.Name, _ = m.Str("name", pyval.Str{Required: true, Min: 1, Max: notify.NameMax})
		address, _ = m.Str("url", pyval.Str{Required: true, Min: 1, Max: notify.URLMax})
		events, _ = m.StrList("events", true, false, 1)
		if c.Enabled, ok = m.Bool("enabled", false, false); !ok {
			c.Enabled = true
		}
		e2 = m.Done()
	}
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	a, err := s.channelsApp(r, id)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	c.AppID, c.Name = a.ID, pyval.Strip(c.Name)
	if c.Events, err = checkEvents(events); err != nil {
		return nil, err
	}
	if err := s.setURL(ctx, c, address); err != nil {
		return nil, err
	}
	secret := ""
	if c.Kind == "webhook" {
		secret = notify.NewSecret()
		token, err := s.secrets.Encrypt(secret)
		if err != nil {
			return nil, err
		}
		c.Secret = sql.NullString{String: token, Valid: true}
	}
	had, err := s.db.AddChannel(ctx, c, r.user.ID, s.cfg.NotifyMaxChannels)
	if err != nil {
		return nil, err
	}
	if c.ID == 0 {
		return nil, fail(409, fmt.Sprintf("This app already has %d notification channels, the most allowed. Delete one first.", had))
	}
	s.db.Audit(ctx, r.user, "", "notification.create", "app", a.ID, fmt.Sprintf("channel=%d kind=%s host=%s", c.ID, c.Kind, c.Host))
	if c, err = s.channel(ctx, a.ID, c.ID); err != nil {
		return nil, err
	}
	return &response{status: 201, value: channelOut(c, secret)}, nil
}

func (s *Server) updateChannel(r *request) (*response, error) {
	id, e1 := r.id("app_id")
	channel, e2 := r.id("channel_id")
	m, e3 := pyval.Body(r.body, r.sent)
	var name, address string
	var events []string
	var on, named, moved, chosen, switched bool
	if e3 == nil {
		name, named = m.Str("name", pyval.Str{Nullable: true, Min: 1, Max: notify.NameMax})
		address, moved = m.Str("url", pyval.Str{Nullable: true, Min: 1, Max: notify.URLMax})
		events, chosen = m.StrList("events", false, true, 1)
		on, switched = m.Bool("enabled", false, true)
		e3 = m.Done()
	}
	if err := pyval.Join(e1, e2, e3); err != nil {
		return nil, err
	}
	a, err := s.channelsApp(r, id)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	c, err := s.channel(ctx, a.ID, channel)
	if err != nil {
		return nil, err
	}
	if chosen {
		if c.Events, err = checkEvents(events); err != nil {
			return nil, err
		}
	}
	if named {
		c.Name = pyval.Strip(name)
	}
	if switched {
		c.Enabled = on
	}
	if moved {
		if err := s.setURL(ctx, c, address); err != nil {
			return nil, err
		}
	}
	if err := store.SaveChannel(ctx, s.db, c); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "notification.update", "app", a.ID, fmt.Sprintf("channel=%d host=%s", c.ID, c.Host))
	return &response{status: 200, value: channelOut(c, "")}, nil
}

func (s *Server) deleteChannel(r *request, a *store.App, c *store.Channel) (*response, error) {
	if err := s.db.DeleteChannel(r.Context(), c.ID); err != nil {
		return nil, err
	}
	s.db.Audit(r.Context(), r.user, "", "notification.delete", "app", a.ID, fmt.Sprintf("channel=%d", c.ID))
	return r.noContent()
}

func (s *Server) testChannel(r *request, a *store.App, c *store.Channel) (*response, error) {
	if err := s.limit.CheckNotifyTest(r.Context(), r.user.ID); err != nil {
		return nil, err
	}
	n, err := s.work.TestChannel(r.Context(), a, c)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: pyjson.Obj{{K: "status", V: n.Status}, {K: "error", V: null(n.Error)}}}, nil
}

// --- deploy hooks ---
//
// A hook's token lets a build system deploy an app, and nothing else: it can only name another tag or digest of the image
// that the app already has. It works for as long as whoever made it is an owner of the project.

const (
	hookTagMax = 128
	notFound   = "Not found." // the answer to every bad token, so nobody learns why
)

var (
	hookTag    = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_.-]*$")
	hookDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")
)

func hookOut(h *store.Hook) pyjson.Obj {
	return pyjson.Obj{{K: "enabled", V: h.Hash.Valid}, {K: "prefix", V: null(h.Prefix)}, {K: "created_at", V: h.CreatedAt.JSON()}, {K: "last_triggered_at", V: h.Last.JSON()}}
}

func (s *Server) hook(ctx context.Context, app int64) (*store.Hook, error) {
	h, err := store.HookOf(ctx, s.db, app)
	if err == nil && h == nil {
		return nil, fail(404, noApp)
	}
	return h, err
}

func (s *Server) getHook(r *request) (*response, error) {
	id, err := r.id("app_id")
	if err != nil {
		return nil, err
	}
	a, err := s.managedApp(r, id, noApp)
	if err != nil {
		return nil, err
	}
	h, err := s.hook(r.Context(), a.ID)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: hookOut(h)}, nil
}

// owns reports whether a user may give others the right to deploy an app: an owner of its project (K217).
func (s *Server) owns(ctx context.Context, a *store.App, user int64) (bool, error) {
	if !a.ProjectID.Valid {
		return a.OwnerID == user, nil
	}
	m, err := store.MembershipOf(ctx, s.db, a.ProjectID.Int64, user)
	return m != nil && m.Role == "owner", err
}

// ownedHook returns an app's hook to someone who may change it.
func (s *Server) ownedHook(r *request, a *store.App) (*store.Hook, error) {
	switch ok, err := s.owns(r.Context(), a, r.user.ID); {
	case err != nil:
		return nil, err
	case !ok:
		return nil, fail(403, "Only a project owner can manage the deploy hook.")
	case a.Status == "suspended":
		return nil, fail(403, appSuspended)
	}
	return s.hook(r.Context(), a.ID)
}

// createHook makes a hook, or replaces the token of the one there is.
func (s *Server) createHook(r *request, a *store.App) (*response, error) {
	was, err := s.ownedHook(r, a)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	token := security.NewHookToken()
	prefix := token[:len(security.HookPrefix)+6]
	if err := store.SetHook(ctx, s.db, a.ID, &store.Hook{Hash: sql.NullString{String: security.HashAPIKey(token), Valid: true},
		Prefix: sql.NullString{String: prefix, Valid: true}, CreatedAt: store.Now(), By: sql.NullInt64{Int64: r.user.ID, Valid: true}}); err != nil {
		return nil, err
	}
	action := "app.deploy_hook_create"
	if was.Hash.Valid {
		action = "app.deploy_hook_rotate"
	}
	s.db.Audit(ctx, r.user, "", action, "app", a.ID, "prefix="+prefix)
	h, err := s.hook(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	return &response{status: 201, value: append(hookOut(h), pyjson.KV{K: "token", V: token}, pyjson.KV{K: "url", V: s.cfg.PublicURL + "/hooks/deploy/" + token})}, nil
}

func (s *Server) revokeHook(r *request, a *store.App) (*response, error) {
	h, err := s.ownedHook(r, a)
	if err != nil {
		return nil, err
	}
	if h.Hash.Valid {
		if err := store.SetHook(r.Context(), s.db, a.ID, &store.Hook{}); err != nil {
			return nil, err
		}
		s.db.Audit(r.Context(), r.user, "", "app.deploy_hook_revoke", "app", a.ID, "prefix="+h.Prefix.String)
	}
	return r.noContent()
}

// hookByPath and hookByHeader are open to everyone, because the token says who may deploy what. In a header it stays out of
// the logs of whatever is in between.
func (s *Server) hookByPath(r *request) (*response, error) { return s.trigger(r, r.params["token"]) }

func (s *Server) hookByHeader(r *request) (*response, error) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "bearer") {
		token = ""
	}
	return s.trigger(r, pyval.Strip(token))
}

// hookedApp finds the app that a token deploys, or nil. A hook whose maker isn't an owner anymore is gone for good.
func (s *Server) hookedApp(ctx context.Context, token string) (*store.App, *store.Hook, error) {
	if !security.IsHookToken(token) {
		return nil, nil, nil
	}
	a, err := store.FindApp(ctx, s.db, "deploy_hook_hash = ?", security.HashAPIKey(token))
	if err != nil || a == nil {
		return nil, nil, err
	}
	h, err := store.HookOf(ctx, s.db, a.ID)
	if err != nil || h == nil {
		return nil, nil, err
	}
	maker, err := s.db.UserByID(ctx, h.By.Int64)
	if err != nil {
		return nil, nil, err
	}
	entitled := false
	if !gone(maker) {
		if entitled, err = s.owns(ctx, a, maker.ID); err != nil {
			return nil, nil, err
		}
	}
	if !entitled {
		return nil, nil, store.SetHook(ctx, s.db, a.ID, &store.Hook{})
	}
	return a, h, nil
}

// hookBlocked returns why an app can't be deployed now, or "".
func (s *Server) hookBlocked(ctx context.Context, a *store.App, h *store.Hook) (string, error) {
	if a.Status == "suspended" {
		return "This app is suspended, so it can't be deployed.", nil
	}
	if a.ProjectID.Valid {
		ps, err := store.Projects(ctx, s.db, "WHERE p.id = ?", a.ProjectID.Int64)
		if err != nil {
			return "", err
		}
		if len(ps) > 0 && ps[0].Status == "suspended" {
			return "This app's project is suspended, so it can't be deployed.", nil
		}
	}
	for _, id := range []int64{a.OwnerID, h.By.Int64} {
		u, err := s.db.UserByID(ctx, id)
		if err != nil {
			return "", err
		}
		if u == nil || u.Status != "active" {
			return "This app's owner account isn't active, so it can't be deployed.", nil
		}
	}
	if a.Sleeping {
		return "This app is asleep. Wake it first, then trigger the deploy again.", nil
	}
	return "", nil
}

// hookImage returns the image that a request asks for, or "" to look at the one that the app has.
func hookImage(a *store.App, body pyjson.Obj) (string, error) {
	for _, kv := range body {
		if kv.K != "tag" && kv.K != "digest" {
			return "", fail(422, "Send an empty body, or JSON with only `tag` or `digest`.")
		}
	}
	tag, _ := body.Get("tag")
	digest, _ := body.Get("digest")
	repo := registry.Repository(a.Image)
	switch {
	case tag != nil && digest != nil:
		return "", fail(422, "Send `tag` or `digest`, not both.")
	case tag != nil:
		t, _ := tag.(string)
		if len(t) > hookTagMax || !hookTag.MatchString(t) {
			return "", fail(422, "`tag` isn't a valid image tag.")
		}
		return repo + ":" + t, nil
	case digest != nil:
		d, _ := digest.(string)
		if !hookDigest.MatchString(d) {
			return "", fail(422, "`digest` must look like sha256:<64 hex characters>.")
		}
		return repo + "@" + d, nil
	}
	return "", nil
}

func (s *Server) trigger(r *request, token string) (*response, error) {
	var body pyjson.Obj
	if r.body != nil {
		var ok bool
		if body, ok = r.body.(pyjson.Obj); !ok {
			return nil, pyval.Errors{{Type: "dict_type", Loc: []any{"body"}, Msg: "Input should be a valid dictionary", Input: r.body}}
		}
	}
	ctx, ip := s.set.Hold(r.Context()), clientIP(r.Request)
	if err := s.limit.CheckHookIP(ctx, ip); err != nil {
		return nil, err
	}
	a, h, err := s.hookedApp(ctx, token)
	if err != nil {
		return nil, err
	}
	if a == nil {
		s.limit.HookUnknown(ctx, ip)
		return nil, fail(404, notFound)
	}
	if err := s.limit.CheckHook(ctx, a.ID); err != nil {
		return nil, err
	}
	if why, err := s.hookBlocked(ctx, a, h); err != nil {
		return nil, err
	} else if why != "" {
		return nil, fail(409, why)
	}
	ref, err := hookImage(a, body)
	if err != nil {
		return nil, err
	}
	outcome := reconciler.Updated
	if ref != "" && ref != a.Image {
		img, err := s.checkImage(ctx, ref, a)
		if err != nil {
			return nil, err
		}
		if ok, err := store.HookDeploy(ctx, s.db, a.ID, h.Hash.String, ref, img.digest, img.uid); err != nil {
			return nil, err
		} else if !ok {
			return nil, s.hookLate(ctx, token)
		}
	} else {
		if outcome, err = s.work.Refresh(ctx, a, nil); err != nil {
			return nil, err
		}
		switch outcome {
		case reconciler.Unknown:
			return nil, fail(502, "Couldn't reach the registry to check the image. Try again in a moment.")
		case reconciler.Rejected:
			return nil, fail(422, a.UpdateError.String)
		}
	}
	if err := store.HookUsed(ctx, s.db, a.ID, h.Hash.String); err != nil {
		return nil, err
	}
	s.db.Audit(ctx, nil, "deploy-hook:"+h.Prefix.String, "app.deploy_hook_trigger", "app", a.ID, "result="+string(outcome))
	now, err := store.FindApp(ctx, s.db, "id = ?", a.ID)
	if err != nil {
		return nil, err
	}
	if now == nil {
		return nil, fail(404, notFound)
	}
	return &response{status: 200, value: pyjson.Obj{{K: "result", V: string(outcome)}, {K: "image", V: now.Image}, {K: "status", V: now.Status}}}, nil
}

// hookLate says why an app couldn't be deployed anymore once its new image was checked.
func (s *Server) hookLate(ctx context.Context, token string) error {
	a, h, err := s.hookedApp(ctx, token)
	if err != nil {
		return err
	}
	if a == nil {
		return fail(404, notFound)
	}
	why, err := s.hookBlocked(ctx, a, h)
	if err != nil {
		return err
	}
	slog.Info("a deploy hook was too late", "app", a.ID, "why", why)
	if why == "" {
		why = "This app was changed meanwhile. Try again in a moment."
	}
	return fail(409, why)
}
