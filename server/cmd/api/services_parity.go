//go:build parity

package main

import (
	"os"
	"strings"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/httpapi"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/registry/registrytest"
	"github.com/seaburr/picopaas/server/internal/servicetest"
)

// services are stand-ins that the Python server has too. Only the binary for comparisons is built this way. FAKE_SERVICES is
// the address of a Python test's fakes or a file with what the stand-ins know.
func services(cfg *config.Config) (reconciler.Deps, httpapi.Cluster, error) {
	from := os.Getenv("FAKE_SERVICES")
	if strings.HasPrefix(from, "http://") {
		r := servicetest.Remote(from)
		return reconciler.Deps{Databases: r.Databases, Objects: r.Store(), Images: r, Jobs: r, Notify: r.Notify()}, r, nil
	}
	s, err := servicetest.Load(from)
	if err != nil {
		return reconciler.Deps{}, nil, err
	}
	d := reconciler.Deps{Kube: kube.New(cfg.Work.KubeURL), Databases: s.Databases, Objects: s.Store(), Images: registrytest.File(os.Getenv("FAKE_REGISTRY")), Notify: s.Notify()}
	return d, d.Kube, nil
}
