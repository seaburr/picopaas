//go:build parity

package main

import (
	"os"
	"strings"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/httpapi"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/registry/registrytest"
	"github.com/seaburr/picopaas/server/internal/servicetest"
)

// now runs a job at once, so that a comparison sees how it ended.
func now(job func()) { job() }

// services are stand-ins that the Python server has too. Only the binary for comparisons is built this way. FAKE_SERVICES is
// the address of a Python test's fakes or a file with what the stand-ins know.
func services(cfg *config.Config) (reconciler.Deps, httpapi.Outside, error) {
	from := os.Getenv("FAKE_SERVICES")
	if strings.HasPrefix(from, "http://") {
		r := servicetest.Remote(from)
		if os.Getenv("FAKE_PLATFORM_DB") == "mysql" { // SQLite is open by now; only whether the platform's own backups work depends on this
			cfg.DatabaseURL = "mysql://not-used"
		}
		return reconciler.Deps{Databases: r.Databases, Objects: r.Store(), Images: r, Jobs: r, Snapshots: r, Runner: r.Backups(), Notify: r.Notify()}, httpapi.Outside{Cluster: r, Images: r, GitHub: r.GitHub(), Model: r.Model(), Later: now}, nil
	}
	s, err := servicetest.Load(from)
	if err != nil {
		return reconciler.Deps{}, httpapi.Outside{}, err
	}
	d := reconciler.Deps{Kube: kube.New(cfg.Work.KubeURL), Databases: s.Databases, Objects: s.Store(), Images: registrytest.File(os.Getenv("FAKE_REGISTRY")), Runner: s.Backups(cfg), Notify: s.Notify()}
	return d, httpapi.Outside{Cluster: d.Kube, Images: s, GitHub: kaisen.GitHubAPI(cfg.Work.KubeURL + "/github"), Model: kaisen.Anthropic{Config: cfg, Base: cfg.Work.KubeURL + "/model"}, Later: now}, nil
}
