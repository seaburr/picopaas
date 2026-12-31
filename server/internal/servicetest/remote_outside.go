package servicetest

import (
	"context"

	"github.com/seaburr/picopaas/server/internal/kaisen"
)

// GitHub asks the test's own.
func (r Remote) GitHub() kaisen.GitHub { return remoteGitHub{r} }

type remoteGitHub struct{ r Remote }

func (g remoteGitHub) ask(ctx context.Context, method string, into any, args ...any) error {
	out := struct {
		Refused, Code string
		Status        int
	}{}
	if err := g.r.ask(ctx, "github", method, &both{into, &out}, args...); err != nil {
		return err
	}
	if out.Refused != "" {
		return &kaisen.GitHubError{Text: out.Refused, Code: out.Code, Status: out.Status}
	}
	return nil
}

func (g remoteGitHub) CheckRepo(ctx context.Context, token, repo string) (string, error) {
	var out struct{ Said string }
	err := g.ask(ctx, "check_repo", &out, token, repo)
	return out.Said, err
}

func (g remoteGitHub) Push(ctx context.Context, token string, c kaisen.Commit) (*kaisen.Pushed, error) {
	out := &kaisen.Pushed{}
	if err := g.ask(ctx, "push", out, token, c); err != nil {
		return nil, err
	}
	return out, nil
}

// Model asks the test's own.
func (r Remote) Model() kaisen.Model { return remoteModel{r} }

type remoteModel struct{ r Remote }

func (m remoteModel) ask(ctx context.Context, method string, into any, args ...any) error {
	out := struct {
		Refused string
		Silent  bool
	}{}
	if err := m.r.ask(ctx, "model", method, &both{into, &out}, args...); err != nil {
		return err
	}
	switch {
	case out.Silent:
		return kaisen.ErrSilent
	case out.Refused != "":
		return kaisen.ModelError(out.Refused)
	}
	return nil
}

func (m remoteModel) Improve(ctx context.Context, key, brief string) (*kaisen.Reply, error) {
	out := &kaisen.Reply{}
	if err := m.ask(ctx, "create", out, key, map[string]any{"model": kaisen.DefaultModel, "effort": "low", "role": "improve",
		"messages": []any{map[string]string{"role": "user", "content": kaisen.ImproveRequest(brief)}}}); err != nil {
		return nil, err
	}
	return out, nil
}

func (m remoteModel) CheckKey(ctx context.Context, key, model string) error {
	return m.ask(ctx, "retrieve_model", &struct{}{}, key, model)
}
