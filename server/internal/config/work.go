package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Work is what the reconciler and the other background jobs need.
type Work struct {
	Reconciler bool   // run them in this process
	KubeURL    string // a Kubernetes API that needs no credentials, such as kubectl proxy; "" = the cluster the server runs in

	MySQLProcedures                 bool   // the MySQL administrator may only call the procedures in deploy/mysql
	MySQLCA                         string // a file
	PGStatementMillis, PGIdleMillis int
	PGHardRatio                     float64 // an app this many times over its database limit loses PostgreSQL altogether

	Storage                         Storage
	DBQuotaEvery, StorageQuotaEvery time.Duration
	ImageWatchEvery, AuditRetention time.Duration
	SampleEvery                     time.Duration // of what apps use
	Traffic, KubeletTLS             bool          // measure what apps send and receive, and check the nodes' certificates for that
	FlowRelay                       string        // address of the Hubble relay; "" = don't watch what apps connect to
	Backups, VolumeBackups          bool          // set up, and allowed to put their key into apps' namespaces
	BackupEndpoint                  string        // URL
}

// Storage says how to reach the object store: DigitalOcean with a region and a token, or Garage with the rest.
type Storage struct{ Region, Token, KeyID, Secret, AdminURL, AdminToken, Endpoint string }

func (s *Storage) complete(provider string) bool {
	if s.KeyID == "" || s.Secret == "" {
		return false
	}
	if provider == "generic" {
		return s.AdminURL != "" && s.AdminToken != "" && s.Endpoint != ""
	}
	return s.Token != ""
}

func loadWork(provider string, str func(k, def string) string, num func(string, int) int) (w Work, err error) {
	seconds := func(k string, def int) time.Duration { return time.Duration(num(k, def)) * time.Second }
	w = Work{
		Reconciler: str("RECONCILER_ENABLED", "0") == "1", KubeURL: str("KUBE_API_URL", ""),
		MySQLProcedures: str("MYSQL_ADMIN_USE_PROCEDURES", "") == "1", MySQLCA: str("MYSQL_SSL_CA", ""),
		PGStatementMillis: num("PG_STATEMENT_TIMEOUT_MS", 60000), PGIdleMillis: num("PG_IDLE_TX_TIMEOUT_MS", 60000),
		Storage: Storage{Region: str("SPACES_REGION", "atl1"), Token: str("DIGITALOCEAN_TOKEN", ""),
			KeyID:  str("OBJECT_STORE_ACCESS_KEY_ID", str("SPACES_ACCESS_KEY_ID", "")),
			Secret: str("OBJECT_STORE_SECRET_ACCESS_KEY", str("SPACES_SECRET_ACCESS_KEY", ""))},
		DBQuotaEvery: seconds("DB_QUOTA_POLL_SECONDS", 60), StorageQuotaEvery: seconds("STORAGE_QUOTA_POLL_SECONDS", 300),
		ImageWatchEvery: time.Duration(num("IMAGE_WATCH_MINUTES", 10)) * time.Minute,
		AuditRetention:  time.Duration(num("AUDIT_RETENTION_DAYS", 90)) * 24 * time.Hour,
		SampleEvery:     seconds("METRICS_SAMPLE_SECONDS", 60), Traffic: str("ABUSE_TRAFFIC_ENABLED", "0") == "1", KubeletTLS: str("ABUSE_KUBELET_TLS_VERIFY", "1") != "0",
		BackupEndpoint: strings.TrimRight(str("BACKUP_ENDPOINT", ""), "/"),
	}
	if str("ABUSE_FLOWS_ENABLED", "0") == "1" {
		w.FlowRelay = str("ABUSE_FLOWS_RELAY_ADDR", "hubble-relay.kube-system.svc:80")
	}
	if provider == "generic" {
		w.Storage.Region, w.Storage.AdminURL = str("OBJECT_STORE_REGION", "garage"), str("GARAGE_ADMIN_URL", "")
		w.Storage.AdminToken, w.Storage.Endpoint = str("GARAGE_ADMIN_TOKEN", ""), str("OBJECT_STORE_ENDPOINT", "")
	}
	raw := str("PG_HARD_CAP_RATIO", "2.0")
	if w.PGHardRatio, err = strconv.ParseFloat(strings.TrimSpace(raw), 64); err != nil || !(w.PGHardRatio >= 1) {
		return w, fmt.Errorf("PG_HARD_CAP_RATIO must be a number of at least 1 (got %q)", raw)
	}
	for name, every := range map[string]time.Duration{"DB_QUOTA_POLL_SECONDS": w.DBQuotaEvery, "STORAGE_QUOTA_POLL_SECONDS": w.StorageQuotaEvery, "IMAGE_WATCH_MINUTES": w.ImageWatchEvery,
		"METRICS_SAMPLE_SECONDS": w.SampleEvery} {
		if every <= 0 {
			return w, fmt.Errorf("%s must be at least 1", name)
		}
	}
	if region := str("BACKUP_REGION", ""); w.BackupEndpoint == "" && provider == "generic" {
		w.BackupEndpoint = strings.TrimRight(w.Storage.Endpoint, "/")
	} else if w.BackupEndpoint == "" && region != "" {
		w.BackupEndpoint = "https://" + region + ".digitaloceanspaces.com"
	}
	w.Backups = str("BACKUPS_ENABLED", "0") == "1" && w.BackupEndpoint != "" && str("BACKUP_BUCKET", "") != "" &&
		str("BACKUP_ACCESS_KEY_ID", "") != "" && str("BACKUP_SECRET_ACCESS_KEY", "") != ""
	w.VolumeBackups = w.Backups && str("BACKUP_KEY_SCOPED", "0") == "1"
	return w, nil
}
