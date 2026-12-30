package httpapi

import (
	"context"
	"database/sql"
	"fmt"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/pyval"
	"github.com/seaburr/picopaas/server/internal/security"
	"github.com/seaburr/picopaas/server/internal/store"
)

const keyNameMax = 64

func (s *Server) createKey(r *request) (*response, error) {
	name, scope := sql.NullString{}, "full"
	if r.body != nil { // the body is optional
		m, err := pyval.Body(r.body, r.sent)
		if err != nil {
			return nil, err
		}
		if v, ok := m.Str("name", pyval.Str{Nullable: true}); ok {
			switch v = pyval.Strip(v); {
			case utf8.RuneCountInString(v) > keyNameMax:
				m.Refuse("name", fmt.Sprintf("Name must be %d characters or fewer.", keyNameMax))
			case !pyval.Printable(v):
				m.Refuse("name", "Name can only contain printable characters.")
			}
			name = sql.NullString{String: v, Valid: v != ""}
		}
		if v, ok := m.OneOf("scope", false, false, "read", "full"); ok {
			scope = v
		}
		if err := m.Done(); err != nil {
			return nil, err
		}
	}
	ctx := r.Context()
	active, err := s.db.ActiveKeys(ctx, r.user.ID)
	if err != nil {
		return nil, err
	}
	if active >= s.cfg.MaxActiveAPIKeys {
		return nil, fail(409, fmt.Sprintf("You already have %d active API keys, the most allowed. Revoke one you no longer use.", active))
	}
	raw := security.NewAPIKey()
	k, err := s.db.CreateKey(ctx, r.user.ID, security.HashAPIKey(raw), security.DisplayPrefix(raw), name, scope)
	if err != nil {
		return nil, err
	}
	s.db.Audit(ctx, r.user, "", "apikey.create", "api_key", k.ID, "prefix="+k.Prefix+" scope="+scope)
	return &response{status: 201, value: pyjson.Obj{{K: "id", V: k.ID}, {K: "key", V: raw}, {K: "prefix", V: k.Prefix},
		{K: "name", V: null(k.Name)}, {K: "scope", V: k.Scope}, {K: "created_at", V: k.CreatedAt.JSON()}}}, nil
}

func keyOut(k *store.APIKey) pyjson.Obj {
	return pyjson.Obj{{K: "id", V: k.ID}, {K: "prefix", V: k.Prefix}, {K: "name", V: null(k.Name)}, {K: "scope", V: k.Scope},
		{K: "created_at", V: k.CreatedAt.JSON()}, {K: "last_used_at", V: k.LastUsedAt.JSON()}, {K: "revoked_at", V: k.RevokedAt.JSON()},
		{K: "disabled_at", V: k.Disabled.JSON()}, {K: "disabled_reason", V: null(k.DisabledReason)}}
}

func (s *Server) keysOut(ctx context.Context, userID int64) (*response, error) {
	keys, err := s.db.Keys(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make([]pyjson.Obj, len(keys))
	for i, k := range keys {
		out[i] = keyOut(k)
	}
	return &response{status: 200, value: out}, nil
}

func (s *Server) listKeys(r *request) (*response, error) { return s.keysOut(r.Context(), r.user.ID) }

func (s *Server) revokeKey(r *request) (*response, error) {
	id, err := pyval.PathInt("key_id", r.params["key_id"])
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	k, err := s.db.OwnedKey(ctx, id, r.user.ID)
	if err != nil {
		return nil, err
	}
	if k == nil {
		return nil, fail(404, "We can't find that API key. It may already be revoked.")
	}
	if !k.RevokedAt.Valid {
		if _, err := s.db.ExecContext(ctx, "UPDATE api_keys SET revoked_at = ? WHERE id = ?", store.Now(), k.ID); err != nil {
			return nil, err
		}
		s.db.Audit(ctx, r.user, "", "apikey.revoke", "api_key", k.ID, "")
	}
	return r.noContent()
}
