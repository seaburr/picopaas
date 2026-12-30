package config

import (
	"strings"
	"testing"
)

func load(env ...string) (*Config, error) {
	m := map[string]string{}
	for i := 0; i < len(env); i += 2 {
		m[env[i]] = env[i+1]
	}
	return Load(func(k string) string { return m[k] })
}

func TestRefusals(t *testing.T) {
	for _, env := range [][]string{{"ENVIRONMENT", "production"}, {"MAX_REPLICAS", "three"}, {"CLOUD_PROVIDER", "nope"}, {"ROOT_MANAGEMENT_KEY", "too-short"}} {
		if _, err := load(env...); err == nil || strings.Contains(err.Error(), "too-short") {
			t.Errorf("%v: %v", env, err)
		}
	}
}

func TestSecrets(t *testing.T) {
	dev, err := load()
	if err != nil || !dev.Dev || dev.CookieName() != "session" || dev.SecretKey != devSecretKey || dev.FernetKey == "" {
		t.Fatalf("dev: %v", err)
	}
	prod, err := load("ENVIRONMENT", "production", "FERNET_KEY", dev.FernetKey, "FERNET_KEYS_PREVIOUS", " a, ,b ", "LEGACY_HOSTS", "OLD.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if prod.Dev || prod.CookieName() != "__Host-session" || prod.SecretKey == devSecretKey || prod.SecretKey != DeriveSecretKey(dev.FernetKey) {
		t.Error("production must sign with a key derived from FERNET_KEY and use a __Host- cookie")
	}
	if len(prod.FernetOld) != 2 || prod.LegacyHosts[0] != "old.example.com" {
		t.Errorf("%v %v", prod.FernetOld, prod.LegacyHosts)
	}
	if own, _ := load("FERNET_KEY", dev.FernetKey, "SECRET_KEY", "chosen"); own.SecretKey != "chosen" {
		t.Error("SECRET_KEY is ignored")
	}
}

func TestStorage(t *testing.T) {
	keys := []string{"SPACES_ACCESS_KEY_ID", "a", "SPACES_SECRET_ACCESS_KEY", "b"}
	for _, tc := range []struct {
		env  []string
		want bool
	}{
		{nil, false}, {keys, false}, {append(keys, "DIGITALOCEAN_TOKEN", "t"), true}, {append(keys, "CLOUD_PROVIDER", "generic"), false},
		{append(keys, "CLOUD_PROVIDER", "Generic", "GARAGE_ADMIN_URL", "u", "GARAGE_ADMIN_TOKEN", "t", "OBJECT_STORE_ENDPOINT", "e"), true},
	} {
		if c, err := load(tc.env...); err != nil || c.StorageConfigured != tc.want {
			t.Errorf("%v: %v", tc.env, err)
		}
	}
	if c, err := load("CLOUD_PROVIDER", "aws"); err != nil || c.StorageProviderErr == nil {
		t.Error("aws has no object store")
	}
}
