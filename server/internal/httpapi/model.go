package httpapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
)

// The two routes that ask the model without a run.

const improveTime = 9 * time.Minute // for a press, with all its tries

// testKaisen says whether the project's saved key works, or whether there is a token.
func (s *Server) testKaisen(r *request) (*response, error) {
	id, err := r.id("project_id")
	if err != nil {
		return nil, err
	}
	p, err := s.targetProject(r, id, true)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	set, err := s.kaisenSettingsOf(ctx, s.db, p)
	if err != nil {
		return nil, err
	}
	switch r.params["what"] {
	case "anthropic":
		if set.Key == "" {
			return tested(false, "No Anthropic API key is saved for this project yet."), nil
		}
		err := s.model.CheckKey(ctx, set.Key, set.Model)
		var no kaisen.ModelError
		if errors.As(err, &no) {
			return tested(false, kaisen.NewMask(set.Secrets()...).Hide(string(no))), nil
		}
		return tested(true, "Key valid. Selected model available. "+set.WebNote()), err
	case "github":
		if set.Token == "" {
			return tested(false, "No GitHub token is saved for this project yet."), nil
		}
		return tested(true, "A project GitHub token is saved. Builds that choose it can push; use Test on a build's Output card to check a repository."), nil
	}
	return nil, fail(404, noPage)
}

// improveBrief has the model rewrite a draft. The caller decides whether to use it. It costs money, so the daily limits and one
// for presses are checked first, and the cost is recorded whatever becomes of the text.
func (s *Server) improveBrief(r *request) (*response, error) {
	m, err := pyval.Body(r.body, r.sent)
	if err != nil {
		return nil, err
	}
	project, asked := m.ID("project_id", false, true)
	brief, _ := strip(m, "brief", emptyField, pyval.Str{Required: true, Min: 1, Max: kaisen.MaxBrief})
	if err := m.Done(); err != nil {
		return nil, err
	}
	p, err := s.targetProject(r, project, asked)
	if err != nil {
		return nil, err
	}
	ctx, now := r.Context(), time.Now()
	set, err := s.kaisenSettingsOf(ctx, s.db, p)
	if err != nil {
		return nil, err
	}
	if set.Key == "" {
		return nil, fail(422, noModelKey)
	}
	if kaisen.Scan(brief, false) != nil {
		return nil, fail(422, "The brief looks like it contains a password, token or key. Remove it before using Improve brief.")
	}
	spent, err := kaisen.SpentSince(ctx, s.db, p.ID, kaisen.Midnight(now))
	if err != nil {
		return nil, err
	}
	if spent >= set.Caps.Day {
		return nil, fail(409, fmt.Sprintf("Daily cap $%.2f reached.", set.Caps.Day))
	}
	if why, err := kaisen.OverLimit(ctx, s.db, p.ID, 0, r.user.ID, true, now); err != nil || why != "" {
		if err == nil {
			err = fail(409, why)
		}
		return nil, err
	}
	if err := s.limit.CheckImprove(ctx, r.user.ID); err != nil {
		return nil, err
	}
	// The call is billed even if the caller has gone, so it goes on and is recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), improveTime)
	defer cancel()
	reply, err := s.model.Ask(ctx, set.Key, kaisen.Improve(brief))
	var no kaisen.ModelError
	switch {
	case errors.As(err, &no):
		return nil, fail(502, "The model call failed: "+string(no))
	case errors.Is(err, kaisen.ErrSilent):
		return nil, fail(504, "The model took too long to answer. Try again.")
	case err != nil:
		return nil, err
	}
	const model = kaisen.DefaultModel
	usd := kaisen.Cost(model, reply.Usage)
	id, err := kaisen.Bill(context.WithoutCancel(ctx), s.db, s.db, p.ID, r.user.ID, "improve", model, reply.Usage)
	if err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "kaisen.brief_improve", "project", p.ID, fmt.Sprintf("model=%s in=%d out=%d usd=%.6f", model, reply.Usage.In, reply.Usage.Out, usd))
	text := pyval.Strip(reply.Text())
	if text == "" {
		return nil, fail(502, "The model returned no text. Try again.")
	}
	if kaisen.Scan(text, false) != nil {
		return nil, fail(502, "The suggestion was discarded. Try again.")
	}
	return &response{status: 200, value: pyjson.Obj{{K: "brief", V: kaisen.Clip(text, kaisen.MaxBrief)}, {K: "model", V: model}, {K: "usd", V: kaisen.Round(usd, 6)}, {K: "improve_id", V: id}}}, nil
}
