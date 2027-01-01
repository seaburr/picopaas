// Package registrytest is a registry whose images are listed in a JSON file: the state of Python's FakeRegistry, so that a
// comparison with the Python server (server/parity) and the Go tests know the same images. The server never uses it.
package registrytest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/seaburr/picopaas/server/internal/registry"
)

// File is the path of such a file. It is read again for each image.
type File string

func (f File) Inspect(_ context.Context, ref string, l *registry.Login) (registry.Info, error) {
	raw, err := os.ReadFile(string(f))
	if err != nil {
		return registry.Info{}, err
	}
	var known struct {
		Sizes       map[string]int64
		Users       map[string]string
		Digests     map[string]string
		Missing     []string
		Failing     []string
		Private     map[string]string // the "user:token" that an image needs
		DefaultSize *int64            `json:"default_size_bytes"`
		DefaultUser string            `json:"default_user"`
	}
	if err := json.Unmarshal(raw, &known); err != nil {
		return registry.Info{}, err
	}
	size, ok := known.Sizes[ref]
	if !ok && known.DefaultSize != nil {
		size, ok = *known.DefaultSize, true
	}
	if !ok || slices.Contains(known.Missing, ref) || slices.Contains(known.Failing, ref) {
		return registry.Info{}, errors.New("no such image")
	}
	if want, ok := known.Private[ref]; ok && (l == nil || l.User+":"+l.Token != want) || l != nil && l.Token == "wrong" {
		return registry.Info{}, registry.ErrNoImage
	}
	user, ok := known.Users[ref]
	if !ok {
		user = known.DefaultUser
	}
	digest, ok := known.Digests[ref]
	if !ok {
		if _, d, pinned := strings.Cut(ref, "@"); pinned {
			digest = d
		} else {
			sum := sha256.Sum256([]byte(ref))
			digest = "sha256:" + hex.EncodeToString(sum[:])
		}
	}
	return registry.Info{Size: size, User: user, Digest: digest}, nil
}

// Digest finds what a tag names now.
func (f File) Digest(ctx context.Context, ref string, l *registry.Login) (string, error) {
	i, err := f.Inspect(ctx, ref, l)
	return i.Digest, err
}
