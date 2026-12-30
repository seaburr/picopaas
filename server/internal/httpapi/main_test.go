package httpapi

import (
	"os"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/seaburr/picopaas/server/internal/security"
)

// TestMain makes password hashing cheap: the scripts here log in dozens of times. TestDefaultCost guards the real cost.
func TestMain(m *testing.M) {
	security.Cost = bcrypt.MinCost
	os.Exit(m.Run())
}
