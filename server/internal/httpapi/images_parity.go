//go:build parity

package httpapi

import (
	"os"

	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/registry/registrytest"
)

// Only the binary for comparisons with the Python server is built this way, and it says so when it can't find its file.
func newImages() registry.Images { return registrytest.File(os.Getenv("FAKE_REGISTRY")) }
