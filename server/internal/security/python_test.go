package security_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/security"
)

const devSecret = "dev-insecure-secret-key-do-not-use-outside-dev"

func key(label string) string {
	h := sha256.Sum256([]byte(label))
	return base64.URLEncoding.EncodeToString(h[:])
}

func python(t *testing.T, stdin []byte, arg string) []byte {
	t.Helper()
	const py = "../../../.venv/bin/python"
	if _, err := os.Stat(py); err != nil {
		if os.Getenv("REQUIRE_PYTHON") != "" {
			t.Fatal("REQUIRE_PYTHON is set and .venv is missing")
		}
		t.Skip("no .venv: the Python cross-check needs the reference server's packages")
	}
	cmd := exec.Command(py, "../../tools/gen_golden.py", arg)
	cmd.Env = append(os.Environ(), "ENVIRONMENT=dev", "DATABASE_URL=sqlite://", "PYTHONDONTWRITEBYTECODE=1", "FERNET_KEY=", "SECRET_KEY=")
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python %s: %v\n%s", arg, err, stderr.String())
	}
	return out
}

type vector struct{ Label, Plain, Token string }
type pw struct {
	Password string `json:"password"`
	Hash     string `json:"hash"`
}

// Everything stored by the Python server must be readable here.
func TestReadsWhatPythonWrote(t *testing.T) {
	var g struct {
		Tokens  []vector
		Bcrypt  []pw
		Session string
		User    int64  `json:"session_user"`
		Derived string `json:"derived_signing_key_sha256"`
	}
	if err := json.Unmarshal(python(t, nil, "--crypto"), &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Tokens) == 0 || len(g.Bcrypt) == 0 {
		t.Fatal("no vectors")
	}
	box, err := fernet.New(key("golden-current"), key("golden-previous"))
	if err != nil {
		t.Fatal(err)
	}
	only, _ := fernet.New(key("golden-current"))
	for _, v := range g.Tokens {
		got, err := box.Decrypt(v.Token)
		if err != nil || got != v.Plain {
			t.Errorf("decrypt (%s): %q, %v", v.Label, got, err)
		}
		old := v.Label == "golden-previous"
		if rot, err := box.NeedsRotation(v.Token); err != nil || rot != old {
			t.Errorf("NeedsRotation (%s) = %v, %v", v.Label, rot, err)
		}
		if _, err := only.Decrypt(v.Token); (err != nil) != old {
			t.Errorf("a key that was not configured: err = %v", err)
		}
	}
	for _, b := range g.Bcrypt {
		if !security.VerifyPassword(b.Password, b.Hash) || security.VerifyPassword("wrong-"+b.Password, b.Hash) {
			t.Errorf("bcrypt verdict differs for a %d-byte password", len(b.Password))
		}
	}
	if got, ok := security.ParseSessionToken(devSecret, g.Session); !ok || got.UserID != g.User || !got.Current(devSecret, "hash-42") || got.Current(devSecret, "hash-43") {
		t.Errorf("session = %+v, %v", got, ok)
	}
	sum := sha256.Sum256([]byte(config.DeriveSecretKey(key("golden-current"))))
	if hex.EncodeToString(sum[:]) != g.Derived {
		t.Error("derived signing key differs")
	}
}

// Rollback to the Python image must stay possible, so everything written here must be readable there.
func TestPythonReadsWhatWeWrite(t *testing.T) {
	box, err := fernet.New(key("golden-current"))
	if err != nil {
		t.Fatal(err)
	}
	type tok struct {
		Plain string `json:"plain"`
		Token string `json:"token"`
	}
	doc := map[string]any{"session_user": 7}
	var toks []tok
	for _, p := range []string{"", "x", "exactly16bytes!!", "päss ☃"} {
		s, err := box.Encrypt(p)
		if err != nil {
			t.Fatal(err)
		}
		toks = append(toks, tok{p, s})
	}
	var pws []pw
	for _, p := range []string{"not-the-password", string(bytes.Repeat([]byte("y"), 100))} {
		h, err := security.HashPassword(p)
		if err != nil {
			t.Fatal(err)
		}
		pws = append(pws, pw{p, h})
	}
	session, err := security.NewSessionToken(devSecret, 7, "hash-7", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	k := security.NewAPIKey()
	doc["tokens"], doc["bcrypt"], doc["session"] = toks, pws, session
	doc["api_key"], doc["api_key_hash"] = k, security.HashAPIKey(k)
	in, _ := json.Marshal(doc)
	if out := python(t, in, "--check-crypto"); string(out) != "ok\n" {
		t.Errorf("python said %q", out)
	}
}

func TestSessionRefusals(t *testing.T) {
	now := time.Now()
	good, _ := security.NewSessionToken(devSecret, 7, "hash-7", now)
	expired, _ := security.NewSessionToken(devSecret, 7, "hash-7", now.Add(-8*24*time.Hour))
	other, _ := security.NewSessionToken("another-signing-key", 7, "hash-7", now)
	none := "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0" + good[len("eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"):]
	for name, tok := range map[string]string{"expired": expired, "wrong key": other, "alg none": none, "empty": "", "cut": good[:len(good)-2]} {
		if _, ok := security.ParseSessionToken(devSecret, tok); ok {
			t.Errorf("%s token accepted", name)
		}
	}
	got, ok := security.ParseSessionToken(devSecret, good)
	if !ok || got.UserID != 7 || !got.Current(devSecret, "hash-7") {
		t.Error("good token refused")
	}
	if got.Current(devSecret, "hash-8") || got.Current("another-signing-key", "hash-7") {
		t.Error("a session outlives its password")
	}
}

func TestFernetRefusesTampering(t *testing.T) {
	box, _ := fernet.New(key("golden-current"))
	s, _ := box.Encrypt("value")
	raw, _ := base64.URLEncoding.DecodeString(s)
	for _, i := range []int{0, 5, 12, 30, len(raw) - 1} {
		bad := bytes.Clone(raw)
		bad[i] ^= 1
		if _, err := box.Decrypt(base64.URLEncoding.EncodeToString(bad)); err == nil {
			t.Errorf("accepted a token with byte %d changed", i)
		}
	}
	for _, bad := range []string{"", "gAAA", "not base64 !"} {
		if _, err := box.Decrypt(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := fernet.New("short"); err == nil {
		t.Error("accepted a short key")
	}
}

func TestDefaultCost(t *testing.T) {
	if security.Cost != 12 || security.DefaultCost != 12 {
		t.Error("new password hashes must cost 12, as in the Python server")
	}
	if security.VerifyPassword("x", "not a hash") {
		t.Error("a broken hash matched")
	}
}
