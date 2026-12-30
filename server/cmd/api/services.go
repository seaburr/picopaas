//go:build !parity

package main

import (
	"os"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/httpapi"
	"github.com/seaburr/picopaas/server/internal/netsafe"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/registry"
)

// services are what the platform works with: the cluster, database servers, the object store and image registries.
func services(cfg *config.Config) (reconciler.Deps, httpapi.Cluster, error) {
	d, err := reconciler.Services(cfg, os.Getenv)
	d.Images = registry.NewClient(&netsafe.Dialer{})
	return d, d.Kube, err
}
