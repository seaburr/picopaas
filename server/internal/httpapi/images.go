//go:build !parity

package httpapi

import (
	"github.com/seaburr/picopaas/server/internal/netsafe"
	"github.com/seaburr/picopaas/server/internal/registry"
)

func newImages() registry.Images { return registry.NewClient(&netsafe.Dialer{}) }
