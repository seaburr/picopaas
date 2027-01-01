package reconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/server/internal/kube/kubetest"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

const pull = "/api/v1/namespaces/app-1/secrets/app-1-pull"

// locked is a registry that wants the user me with this token.
type locked string

func (t locked) Inspect(_ context.Context, _ string, l *registry.Login) (registry.Info, error) {
	if t == "down" {
		return registry.Info{}, errors.New("no answer")
	}
	if l == nil || l.User != "me" || l.Token != string(t) {
		return registry.Info{}, registry.ErrNoImage
	}
	return registry.Info{Size: 1, User: "10001", Digest: "sha256:two"}, nil
}
func (t locked) Digest(ctx context.Context, ref string, l *registry.Login) (string, error) {
	i, err := t.Inspect(ctx, ref, l)
	return i.Digest, err
}

func (p *platform) login(host, token string) {
	p.exec("DELETE FROM app_registry_logins WHERE app_id = 1 AND host = '" + host + "'")
	p.exec("INSERT INTO app_registry_logins (app_id, host, username, token_encrypted, created_at) VALUES (1, '" + host + "', 'me', '" + p.token(token) + "', '2026-01-01 00:00:00')")
}

// spec is the pod template's JSON.
func (p *platform) spec() string {
	d := p.kube.Get(deployment)
	if d == nil {
		p.t.Fatal("nothing was deployed")
	}
	doc, _ := json.Marshal(d["spec"].(map[string]any)["template"])
	return string(doc)
}

// The nodes get the login for the registry of the app's image and no other, and lose it with the image.
func TestPullSecret(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "pending", map[string]string{"image": "'ghcr.io/me/app:1'"})
	p.login("ghcr.io", "first")
	p.login("reg.example.com", "for another registry")
	p.pass()
	s := p.kube.Get(pull)
	if s == nil || s["type"] != "kubernetes.io/dockerconfigjson" {
		t.Fatal(s)
	}
	if got := fmt.Sprint(s["stringData"], s["data"]); !strings.Contains(got, `"ghcr.io":{"username":"me","password":"first"`) || strings.Contains(got, "another registry") {
		t.Error(got)
	}
	before := p.spec()
	if !strings.Contains(before, `"imagePullSecrets":[{"name":"app-1-pull"}]`) {
		t.Error(before)
	}
	p.ready()
	p.pass()
	p.status("running")

	p.login("ghcr.io", "second")
	p.pass()
	if got := fmt.Sprint(p.kube.Get(pull)); !strings.Contains(got, `"password":"second"`) {
		t.Error("the new token isn't there:", got)
	}
	if p.spec() != before {
		t.Error("a new token started new pods")
	}
	p.exec("UPDATE apps SET image = 'docker.io/open/app:1', status = 'pending' WHERE id = 1")
	p.pass()
	if p.kube.Get(pull) != nil || strings.Contains(p.spec(), "imagePullSecrets") {
		t.Error("the login is still there")
	}
}

func TestPullSecretOfJobs(t *testing.T) {
	t.Parallel()
	p := setup(t, "KAISEN_RUNTIME_IMAGE", "ghcr.io/kaisen/runtime:1")
	p.app(1, "running", map[string]string{"image": "'ghcr.io/me/app:1'"})
	p.login("ghcr.io", "first")
	for image, want := range map[string]bool{"ghcr.io/me/app:1": true, "ghcr.io/kaisen/runtime:1": false, "reg.example.com/app:1": false} {
		p.exec("UPDATE apps SET image = '" + image + "' WHERE id = 1")
		d, err := p.load(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.jobApp(t.Context(), d).Private; got != want {
			t.Errorf("%s: %v", image, got)
		}
	}
}

func TestPullFails(t *testing.T) {
	t.Parallel()
	for private, want := range map[bool]string{true: "login saved for its registry", false: "that it's public"} {
		p := setup(t)
		p.app(1, "pending", map[string]string{"image": "'ghcr.io/me/app:1'"})
		if private {
			p.login("ghcr.io", "old")
		}
		p.pass()
		p.kube.Put(pod, kubetest.Object{"metadata": map[string]any{"name": "p", "namespace": "app-1", "creationTimestamp": "2026-01-01T00:00:00Z"}, "status": map[string]any{"phase": "Pending",
			"containerStatuses": []any{map[string]any{"name": "app", "restartCount": 0, "state": map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff"}}}}}})
		p.pass()
		var detail, reason string
		if err := p.plain.QueryRow("SELECT COALESCE(status_detail, ''), COALESCE(status_reason, '') FROM apps WHERE id = 1").Scan(&detail, &reason); err != nil || !strings.Contains(detail, want) || reason != "image_pull" {
			t.Errorf("private %v: %q %q %v", private, detail, reason, err)
		}
	}
}

// A token that has expired shows on the app before its image is needed again, and goes away with a new one.
func TestExpiredLogin(t *testing.T) {
	t.Parallel()
	p := setup(t)
	p.app(1, "running", map[string]string{"image": "'ghcr.io/me/app:1'"})
	refresh := func(want Outcome) string {
		t.Helper()
		a, err := store.FindApp(t.Context(), p.db, "id = 1")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := p.Refresh(t.Context(), a, nil); err != nil || got != want {
			t.Errorf("%s, %v, want %s", got, err, want)
		}
		var s string
		if err := p.plain.QueryRow("SELECT COALESCE(image_update_error, '') FROM apps WHERE id = 1").Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	p.Deps.Images = locked("new")
	if s := refresh(Unknown); s != "" { // without a login nobody can say what is wrong
		t.Error(s)
	}
	p.login("ghcr.io", "old")
	if s := refresh(Rejected); !strings.Contains(s, "The login saved for ghcr.io") || strings.Contains(s, "old") {
		t.Error(s)
	}
	p.Deps.Images = locked("down")
	refresh(Unknown)
	p.exec("UPDATE app_registry_logins SET token_encrypted = 'broken'")
	refresh(Rejected)
	p.Deps.Images = locked("new")
	p.login("ghcr.io", "new")
	if s := refresh(Updated); s != "" {
		t.Error(s)
	}
	p.exec("UPDATE app_registry_logins SET token_encrypted = 'broken'")
	p.pass()
	p.status("error")

	p.exec("UPDATE apps SET deleted_at = '2026-01-02 00:00:00' WHERE id = 1")
	p.pass()
	p.is("SELECT COUNT(*) FROM app_registry_logins", "0")
}
