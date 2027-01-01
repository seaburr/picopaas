package servicetest

import (
	"context"

	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// GitHub asks the test's own.
func (r Remote) GitHub() kaisen.GitHub { return remoteGitHub{r} }

type remoteGitHub struct{ r Remote }

func (g remoteGitHub) ask(ctx context.Context, method string, into any, args ...any) error {
	out := struct {
		Refused, Code, Link string
		Status              int
	}{}
	if err := g.r.ask(ctx, "github", method, &both{into, &out}, args...); err != nil {
		return err
	}
	if out.Refused != "" {
		return &kaisen.GitHubError{Text: out.Refused, Code: out.Code, Status: out.Status, URL: out.Link}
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

func (g remoteGitHub) CheckOutside(ctx context.Context, token string, c kaisen.Commit) error {
	return g.ask(ctx, "check_outside", &struct{}{}, token, c)
}

func (g remoteGitHub) FreeBranch(ctx context.Context, token string, c kaisen.Commit) (string, error) {
	var out struct{ Said string }
	err := g.ask(ctx, "free_branch", &out, token, c)
	return out.Said, err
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

func (m remoteModel) Ask(ctx context.Context, key string, t *kaisen.Talk) (*kaisen.Reply, error) {
	args := pyjson.Obj{{K: "model", V: t.Model}, {K: "messages", V: t.Messages}, {K: "effort", V: t.Effort}, {K: "role", V: string(t.Role)}}
	if t.Role != kaisen.Improver {
		args = append(args, pyjson.KV{K: "guidance", V: t.Guidance}, pyjson.KV{K: "web", V: nil})
		if t.Web {
			var domains []any
			for _, d := range t.Domains {
				domains = append(domains, d)
			}
			args[len(args)-1].V = pyjson.Obj{{K: "allowed_domains", V: domains}}
		}
	}
	sent, err := pyjson.Marshal(args, pyjson.Default)
	if err != nil {
		return nil, err
	}
	var out struct {
		Content, Stop string
		Usage         kaisen.Usage
	}
	if err := m.ask(ctx, "create", &out, key, string(sent)); err != nil {
		return nil, err
	}
	content, err := pyjson.UnmarshalText(out.Content)
	if err != nil {
		return nil, err
	}
	list, _ := content.([]any)
	return &kaisen.Reply{Content: list, Stop: out.Stop, Usage: out.Usage}, nil
}

func (m remoteModel) CheckKey(ctx context.Context, key, model string) error {
	return m.ask(ctx, "retrieve_model", &struct{}{}, key, model)
}
