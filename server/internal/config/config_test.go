package config

import (
	"log/slog"
	"strings"
	"testing"
	"time"
)

func load(env ...string) (*Config, error) {
	m := map[string]string{}
	for i := 0; i < len(env); i += 2 {
		m[env[i]] = env[i+1]
	}
	return Load(func(k string) string { return m[k] })
}

func TestRefusals(t *testing.T) {
	for _, env := range [][]string{{"ENVIRONMENT", "production"}, {"MAX_REPLICAS", "three"}, {"CLOUD_PROVIDER", "nope"}, {"ROOT_MANAGEMENT_KEY", "too-short"},
		{"LOG_LEVEL", "loud"}, {"KAISEN_TOOL_SECONDS", "4"}, {"KAISEN_HANG_RETRIES", "11"}, {"KAISEN_MODEL_CALL_SECONDS", "1.5"}, {"KAISEN_HANG_SECONDS", "540"}, {"NODE_CPU_CAP_M", "2 cores"}} {
		if _, err := load(env...); err == nil || strings.Contains(err.Error(), "too-short") {
			t.Errorf("%v: %v", env, err)
		}
	}
}

func TestPatience(t *testing.T) {
	c, err := load("KAISEN_HANG_RETRIES", "0", "KAISEN_TOOL_SECONDS", " 5 ", "KAISEN_HANG_SECONDS", "900", "LOG_LEVEL", "warning", "NODE_CPU_CAP_M", "3500")
	if want := (Patience{5 * time.Minute, 9 * time.Minute, 5 * time.Second, 15 * time.Minute, 0}); err != nil || c.Patience != want || c.LogLevel != slog.LevelWarn || c.NodeCPUM != 3500 || c.NodeMemMi != 2560 {
		t.Errorf("%+v, %v", c, err)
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

func TestCluster(t *testing.T) {
	for k, bad := range map[string][]string{
		"TENANT_EXTRA_PRIVATE_CIDRS":     {"10.0.0.1/8", "0.0.0.0/0", "fd00::/8", "nonsense"},
		"TENANT_EXTRA_RESERVED_CIDRS":    {"1.2.3.4", "1.2.3.0/33"},
		"MYSQL_EGRESS_MODE":              {"open"},
		"PG_EGRESS_NAMESPACE":            {"Data", "a/b", "-a"},
		"OBJECT_STORE_EGRESS_POD_LABELS": {"app", "=x", "app=a b", "app=mysql,"},
		"PG_HARD_CAP_RATIO":              {"0.5", "x", "NaN"},
		"DB_QUOTA_POLL_SECONDS":          {"0", "-5"},
		"IMAGE_WATCH_MINUTES":            {"0"},
	} {
		for _, v := range bad {
			if _, err := load(k, v); err == nil || !strings.Contains(err.Error(), k) {
				t.Errorf("%s=%s: %v", k, v, err)
			}
		}
	}
	c, err := load("TENANT_EXTRA_PRIVATE_CIDRS", "100.0.0.0/16, 10.0.0.0/8", "MYSQL_EGRESS_MODE", "in-cluster", "MYSQL_EGRESS_POD_LABELS", "app=mysql, example.com/tier=db")
	if err != nil {
		t.Fatal(err)
	}
	if n := c.Cluster.PrivateCIDRs; len(n) != 5 || n[4] != "100.0.0.0/16" {
		t.Error(n)
	}
	if e := c.Cluster.MySQL; !e.InCluster || e.Labels["app"] != "mysql" || e.Labels["example.com/tier"] != "db" || e.Namespace != "picopaas-data" {
		t.Error(e)
	}
}

func TestBackups(t *testing.T) {
	keys := []string{"BACKUPS_ENABLED", "1", "BACKUP_BUCKET", "b", "BACKUP_ACCESS_KEY_ID", "k", "BACKUP_SECRET_ACCESS_KEY", "s"}
	for _, x := range []struct {
		more             []string
		backups, volumes bool
		endpoint         string
	}{
		{nil, false, false, ""}, {[]string{"BACKUP_REGION", "nyc3"}, true, false, "https://nyc3.digitaloceanspaces.com"},
		{[]string{"BACKUP_ENDPOINT", "https://b.example.com/", "BACKUP_KEY_SCOPED", "1"}, true, true, "https://b.example.com"},
		{[]string{"CLOUD_PROVIDER", "generic", "OBJECT_STORE_ENDPOINT", "http://g:3900/"}, true, false, "http://g:3900"},
		{[]string{"BACKUP_REGION", "nyc3", "BACKUP_KEY_SCOPED", "1", "BACKUPS_ENABLED", "0"}, false, false, "https://nyc3.digitaloceanspaces.com"},
	} {
		c, err := load(append(keys[:len(keys):len(keys)], x.more...)...)
		if err != nil || c.Work.Backups != x.backups || c.Work.VolumeBackups != x.volumes || c.Work.BackupEndpoint != x.endpoint {
			t.Errorf("%v: %v %+v", x.more, err, c.Work)
		}
	}
}

// A sweep deletes whatever is old among the exports, so they must never share a folder with the repositories.
func TestBackupFolders(t *testing.T) {
	for prefix, want := range map[string]struct {
		folder string
		safe   bool
	}{"": {"", true}, "/": {"", true}, "/a/b//": {"a/b/", true}, "exports": {"exports/", false}, "exports/x": {"exports/x/", false}, "exports2": {"exports2/", true}} {
		b := Backup{Prefix: prefix}
		if b.Folder() != want.folder || b.Repositories() != want.folder+"apps/" || b.ExportsSafe() != want.safe {
			t.Errorf("%q: %q, %q, %v", prefix, b.Folder(), b.Repositories(), b.ExportsSafe())
		}
	}
	if _, err := load("BACKUP_TICK_SECONDS", "0"); err == nil {
		t.Error("a tick that never waits")
	}
}
