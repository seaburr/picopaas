package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/store"
)

const pushTime = 14 * time.Minute // less than what a push may take before it counts as cut off

func tested(ok bool, text string) *response {
	return &response{status: 200, value: pyjson.Obj{{K: "ok", V: ok}, {K: "message", V: text}}}
}

func (s *Server) testOutput(r *request, b ownBuild) (*response, error) {
	ctx := r.Context()
	set, err := s.kaisenSettingsOf(ctx, s.db, &b.in.Project)
	if err != nil {
		return nil, err
	}
	token := b.Output.TokenFor(set, s.secrets)
	switch {
	case b.Output.Mode != "github":
		return tested(false, "Output is set to download only. Choose GitHub first."), nil
	case b.Output.Repo == "":
		return tested(false, "Save a repository URL first."), nil
	case token == "":
		return tested(false, "No access token is available. Add one for this build or in the project's Kaisen settings."), nil
	}
	text, err := s.github.CheckRepo(ctx, token, b.Output.Repo)
	if err == nil {
		return tested(true, text), nil
	}
	var no *kaisen.GitHubError
	if !errors.As(err, &no) {
		return nil, err
	}
	hide, err := s.buildMask(ctx, b)
	if err != nil {
		return nil, err
	}
	return tested(false, hide.Hide(no.Text)), nil
}

// pushBuild starts a push and answers at once: the page asks getPush how it goes. While one runs there's no second one.
func (s *Server) pushBuild(r *request, b ownBuild) (*response, error) {
	ctx := r.Context()
	set, err := s.kaisenSettingsOf(ctx, s.db, &b.in.Project)
	if err != nil {
		return nil, err
	}
	token := b.Output.TokenFor(set, s.secrets)
	if b.Output.Mode != "github" || b.Output.Repo == "" || token == "" {
		return nil, fail(422, "Pushing to GitHub is not set up for this build. Choose GitHub under Output, with a repository and a token.")
	}
	hide, err := s.buildMask(ctx, b)
	if err != nil {
		return nil, err
	}
	var p *kaisen.Push
	var isNew bool
	if err := s.lockBuild(ctx, b, func(tx *store.Tx) (err error) {
		p, isNew, err = kaisen.StartPush(ctx, s.db, tx, b.ID, r.user.ID, time.Now().UTC())
		return err
	}); err != nil {
		return nil, err
	}
	if isNew {
		s.onBuildAudit(r, "kaisen.push", b, fmt.Sprintf("repo=%s push=%d", b.Output.Repo, p.ID))
		id, user, own := p.ID, r.user.ID, *b.Build
		s.later(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushTime)
			defer cancel()
			went, err := kaisen.PushFiles(ctx, s.db, s.github, &own, token, hide)
			if err := kaisen.EndPush(context.WithoutCancel(ctx), s.db, &own, id, user, went, err, hide); err != nil {
				slog.Error("kaisen push failed", "push", id, "err", err)
			}
		})
		if p, err = kaisen.PushByID(ctx, s.db, b.ID, id); err != nil {
			return nil, err
		}
	}
	return &response{status: 202, value: pushView(p)}, nil
}

func (s *Server) getPush(r *request) (*response, error) {
	id, e1 := r.id("build_id")
	push, e2 := r.id("push_id")
	if err := pyval.Join(e1, e2); err != nil {
		return nil, err
	}
	ctx := r.Context()
	b, err := s.readableBuild(r, id)
	if err != nil {
		return nil, err
	}
	if err := kaisen.ExpirePushes(ctx, s.db, b.ID, time.Now().UTC()); err != nil {
		return nil, err
	}
	p, err := kaisen.PushByID(ctx, s.db, b.ID, push)
	if err == nil && p == nil {
		return nil, fail(404, "We can't find that push.")
	}
	if err != nil {
		return nil, err
	}
	return &response{status: 200, value: pushView(p)}, nil
}
