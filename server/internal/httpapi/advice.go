package httpapi

import (
	"cmp"
	"slices"
	"time"

	"github.com/seaburr/picopaas/server/internal/advisor"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Advice about apps. Port of app/routers/advice.py.

func (s *Server) appAdvice(r *request, a *store.App) (*response, error) {
	facts, err := advisor.Load(r.Context(), s.db, s.rules, []*store.App{a}, time.Now())
	if err != nil {
		return nil, err
	}
	out := []pyjson.Obj{}
	for _, f := range facts[0].Findings(false) {
		out = append(out, f.JSON())
	}
	return &response{status: 200, value: pyjson.Obj{{K: "findings", V: out}}}, nil
}

// allAdvice is the advice about every app, the worst first. An administrator can only open the app from here.
func (s *Server) allAdvice(r *request) (*response, error) {
	ctx := r.Context()
	apps, err := store.Apps(ctx, s.db, "TRUE ORDER BY id")
	if err != nil {
		return nil, err
	}
	facts, err := advisor.Load(ctx, s.db, s.rules, apps, time.Now())
	if err != nil {
		return nil, err
	}
	var owners, projects []int64
	for _, a := range apps {
		if owners = append(owners, a.OwnerID); a.ProjectID.Valid {
			projects = append(projects, a.ProjectID.Int64)
		}
	}
	emails, err := s.emails(ctx, owners)
	if err != nil {
		return nil, err
	}
	in, args := store.In(projects)
	rows, err := store.List(ctx, s.db, (*idText).fields, "SELECT id, name FROM projects WHERE id IN "+in, args...)
	if err != nil {
		return nil, err
	}
	names := map[int64]any{}
	for _, p := range rows {
		names[p.id] = p.text
	}
	type found struct {
		*advisor.Finding
		app *store.App
	}
	var all []found
	for i, f := range facts {
		for _, x := range f.Findings(true) {
			all = append(all, found{x, apps[i]})
		}
	}
	slices.SortStableFunc(all, func(a, b found) int {
		return cmp.Or(a.Rank()-b.Rank(), cmp.Compare(a.app.ID, b.app.ID), cmp.Compare(a.Rule, b.Rule))
	})
	out := make([]pyjson.Obj, len(all))
	for i, x := range all {
		x.Action = advisor.Link("Open app", "/apps/"+pyStr(x.app.ID))
		out[i] = append(x.JSON(), pyjson.Obj{{K: "app_id", V: x.app.ID}, {K: "app_name", V: x.app.Name}, {K: "project_id", V: number(x.app.ProjectID)},
			{K: "project_name", V: names[x.app.ProjectID.Int64]}, {K: "owner_email", V: emails[x.app.OwnerID]}}...)
	}
	return &response{status: 200, value: pyjson.Obj{{K: "findings", V: out}}}, nil
}
