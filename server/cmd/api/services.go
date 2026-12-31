//go:build !parity

package main

import (
	"net/http"
	"os"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/httpapi"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/netsafe"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/safely"
)

// handler answers requests.
func handler(api http.Handler, _ *kaisen.Worker) http.Handler { return api }

// services are what the platform works with: the cluster, database servers, the object store and image registries.
func services(cfg *config.Config) (reconciler.Deps, httpapi.Outside, error) {
	d, err := reconciler.Services(cfg, os.Getenv)
	d.Images = registry.NewClient(&netsafe.Dialer{})
	return d, httpapi.Outside{Cluster: d.Kube, Images: kaisen.ImagePod(cfg.KaisenImages), GitHub: kaisen.GitHubAPI("https://api.github.com"),
		Model: kaisen.Anthropic{Config: cfg, Pause: 2 * time.Second}, Later: safely.Go}, err
}
