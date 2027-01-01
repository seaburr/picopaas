package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The login for a private image comes from the environment, whole or not at all.
func TestApplyWithRegistryLogin(t *testing.T) {
	var sent string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = string(b)
		io.WriteString(w, `{"id":1,"name":"tea","status":"pending","hostname":"tea.example.com","created":true}`)
	}))
	defer s.Close()
	t.Setenv("PICOPAAS_URL", s.URL)
	t.Setenv("PICOPAAS_TOKEN", testToken)
	file := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(file, []byte("name: tea\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		user, token, want string
		code              int
	}{{"", "", "", 0}, {"me", "not-the-password", `"registry_login":{"username":"me","token":"not-the-password"}`, 0}, {"me", "", "", 1}, {"", "not-the-password", "", 1}} {
		t.Setenv("PICOPAAS_REGISTRY_USER", x.user)
		t.Setenv("PICOPAAS_REGISTRY_TOKEN", x.token)
		sent = ""
		var buf strings.Builder
		code := Main("test", []string{"apply", "-f", file}, os.Stdin, &buf, &buf)
		out := buf.String()
		if code != x.code || (sent == "") != (x.code != 0) || !strings.Contains(sent, x.want) || x.want == "" && strings.Contains(sent, "registry_login") || strings.Contains(out, "not-the-password") {
			t.Errorf("%q %q: %d %s %s", x.user, x.token, code, out, sent)
		}
	}
}
