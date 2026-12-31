package httpapi

import (
	"crypto/subtle"
	_ "embed"
	"io"

	"github.com/seaburr/picopaas/server/internal/metrics"
	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// The guides, the API's description for programs and people, and the numbers for Prometheus.

// Made by server/tools/gen_golden.py from Python's route table, without the administrators' routes. A test compares the paths
// with the ones here.
//
//go:embed openapi.json
var openAPI []byte

//go:embed swagger.html
var swaggerPage []byte

//go:embed redoc.html
var redocPage []byte

// guides are the only files that can be asked for.
var guides = map[string]string{"start": "START.md", "user": "USER_GUIDE.md", "api": "API.md", "cli": "CLI.md", "recipes": "RECIPES.md"}

// memberOnly answers like an address that doesn't exist unless the caller is signed in and active.
func (s *Server) memberOnly(r *request) error {
	if err := s.resolve(r); err != nil {
		return err
	}
	if r.user == nil || r.user.Status != "active" {
		return fail(404, "Not Found")
	}
	return nil
}

func (s *Server) guide(r *request) (*response, error) {
	if err := s.memberOnly(r); err != nil {
		return nil, err
	}
	name, ok := guides[r.params["key"]]
	if !ok {
		return nil, fail(404, "Not Found")
	}
	return s.markdown(name, "This guide isn't available in this build.")
}

func (s *Server) adminGuide(*request) (*response, error) {
	return s.markdown("ADMIN_GUIDE.md", "The admin guide isn't available in this build (docs/ADMIN_GUIDE.md is missing).")
}

func (s *Server) markdown(name, missing string) (*response, error) {
	if s.Docs == nil {
		return nil, fail(404, missing)
	}
	raw, err := s.Docs.ReadFile(name)
	if err != nil {
		return nil, fail(404, missing)
	}
	return &response{status: 200, value: pyjson.Obj{{K: "markdown", V: string(raw)}}}, nil
}

func (s *Server) openAPIFile(r *request) (*response, error) {
	if err := s.memberOnly(r); err != nil {
		return nil, err
	}
	return &response{status: 200, raw: openAPI}, nil
}

// apiPage is Swagger or ReDoc, which come from a CDN. That's why these two have no content policy (headerWriter).
func apiPage(html []byte) func(*Server, *request) (*response, error) {
	return func(s *Server, r *request) (*response, error) {
		if err := s.memberOnly(r); err != nil {
			return nil, err
		}
		r.header.Set("Content-Type", "text/html; charset=utf-8")
		return &response{status: 200, file: html}, nil
	}
}

// metrics is for Prometheus with its token, or for an administrator in a browser. Nobody else learns that it's there.
func (s *Server) metrics(r *request) (*response, error) {
	if want := s.cfg.MetricsToken; want == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+want)) != 1 {
		if err := s.resolve(r); err != nil {
			return nil, err
		}
		if r.user == nil || !r.user.Admin() || r.user.Status != "active" || r.viaKey {
			return nil, fail(404, "Not found.")
		}
	}
	ctx := r.Context()
	n, err := s.db.Totals(ctx)
	if err != nil {
		return nil, err
	}
	nodes, most := 0, 0
	if l := s.work.Seen(); l != nil {
		nodes = len(l.Nodes)
	}
	if x, ok := s.cfg.MaxNodes.(int64); ok {
		most = int(x)
	}
	one := func(name, help string, n int) metrics.Gauge {
		return metrics.Gauge{Name: "picopaas_" + name, Help: help, Values: []metrics.Value{{N: n}}}
	}
	all := []metrics.Gauge{
		one("users", "Accounts (not deleted)", n.Users), one("apps", "Apps (not deleted)", n.Apps),
		{Name: "picopaas_database_servers", Help: "Database servers", Label: "type", Values: []metrics.Value{{Label: "mysql", N: n.MySQL}, {Label: "psql", N: n.Postgres}}},
		one("volumes", "Apps with a persistent volume", n.Volumes), one("blob_storage_buckets", "Blob storage buckets", n.Buckets), one("databases", "Tenant databases", n.Databases),
		one("cluster_nodes", "Cluster nodes (from the cached health snapshot)", nodes), one("cluster_nodes_max", "Autoscale maximum nodes (MAX_NODES; 0 = not configured)", most),
	}
	r.header.Set("Content-Type", metrics.ContentType)
	r.header.Set("Cache-Control", "no-store")
	return &response{status: 200, stream: func(w io.Writer) error { return s.requests.Write(w, all) }}, nil
}
