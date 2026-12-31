package config

import (
	"errors"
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
	BackupStore                     bool          // the bucket for backups and its key are known
	Backups, VolumeBackups          bool          // that and turned on, and allowed to put their key into apps' namespaces
	BackupEndpoint                  string        // URL
	Backup                          Backup
}

// Backup is how backups are made, and where they go.
type Backup struct {
	Bucket, Prefix, Region, KeyID, Secret string
	SignRegion                            string // what requests are signed for
	PathStyle                             bool   // of the bucket's address
	Image                                 string
	Keep, KeepPlatform                    Keep
	Version                               string // of the platform, for whoever opens a download later
	Platform                              bool   // back up the platform's own database
	PlatformEvery                         time.Duration
	Hour, AtOnce                          int // the hour (UTC) that the daily ones start in, and how many jobs run at the same time
	Every, Deadline, KeepDeleted          time.Duration
	SweepEvery, QueuedMost                time.Duration
	OrphanAge, UploadAge                  time.Duration
	SweepMost                             int
	UploadKiB, VolumeUploadKiB            int // for each job and second
	ExportFor                             time.Duration
	RestoresPerDay                        int
	BucketMost, VolumeExportMost          int64 // bytes
	MeasureEvery, MeasureDeadline         time.Duration
}

// Keep is how many of the newest backups of each kind stay.
type Keep struct{ Last, Daily, Weekly, Monthly int }

// ExportPrefix is where downloads of backups are put, and removed from by age. It must not overlap with the repositories.
const ExportPrefix = "exports/"

// ExportsSafe reports whether it doesn't.
func (b *Backup) ExportsSafe() bool {
	return !strings.HasPrefix(b.Repositories(), ExportPrefix) && !strings.HasPrefix(ExportPrefix, b.Repositories())
}

// Folder is the prefix of everything but the exports.
func (b *Backup) Folder() string {
	if p := strings.Trim(b.Prefix, "/"); p != "" {
		return p + "/"
	}
	return ""
}

// Repositories is where each app has a folder with its repositories.
func (b *Backup) Repositories() string { return b.Folder() + "apps/" }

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

// Patience is how long Kaisen's worker waits before it calls a run stuck, and how often it tries again.
type Patience struct {
	Silence     time.Duration // of the model, without a byte
	Model, Tool time.Duration // one request with its retries, one call of a tool
	Hang        time.Duration // a run without a sign of life; longer than the two above
	Retries     int
}

func loadPatience(getenv func(string) string) (p Patience, err error) {
	between := func(k string, def, least, most int) int {
		v := strings.TrimSpace(getenv(k))
		if v == "" {
			return def
		}
		n, e := strconv.Atoi(v)
		if err == nil && e != nil {
			err = fmt.Errorf("%s must be a whole number (got %q)", k, v)
		} else if err == nil && (n < least || n > most) {
			err = fmt.Errorf("%s must be between %d and %d (got %d)", k, least, most, n)
		}
		return n
	}
	seconds := func(k string, def int) time.Duration { return time.Duration(between(k, def, 5, 24*3600)) * time.Second }
	p = Patience{seconds("KAISEN_MODEL_CALL_SECONDS", 300), seconds("KAISEN_MODEL_CALL_MAX_SECONDS", 540), seconds("KAISEN_TOOL_SECONDS", 420),
		seconds("KAISEN_HANG_SECONDS", 600), between("KAISEN_HANG_RETRIES", 2, 0, 10)}
	if err == nil && p.Hang <= max(p.Model, p.Tool) {
		err = errors.New("KAISEN_HANG_SECONDS must exceed KAISEN_MODEL_CALL_MAX_SECONDS and KAISEN_TOOL_SECONDS")
	}
	return p, err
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
	w.BackupStore = w.BackupEndpoint != "" && str("BACKUP_BUCKET", "") != "" && str("BACKUP_ACCESS_KEY_ID", "") != "" && str("BACKUP_SECRET_ACCESS_KEY", "") != ""
	w.Backups = w.BackupStore && str("BACKUPS_ENABLED", "0") == "1"
	w.VolumeBackups = w.Backups && str("BACKUP_KEY_SCOPED", "0") == "1"
	w.Backup = Backup{Bucket: str("BACKUP_BUCKET", ""), Prefix: str("BACKUP_PREFIX", "backups/"), Region: str("BACKUP_REGION", ""), KeyID: str("BACKUP_ACCESS_KEY_ID", ""),
		Secret: str("BACKUP_SECRET_ACCESS_KEY", ""), PathStyle: provider == "generic", Image: str("BACKUP_IMAGE", "ghcr.io/seaburr/picopaas-backup:latest"),
		Keep:         Keep{num("BACKUP_KEEP_LAST", 3), num("BACKUP_KEEP_DAILY", 1), num("BACKUP_KEEP_WEEKLY", 1), num("BACKUP_KEEP_MONTHLY", 1)},
		KeepPlatform: Keep{0, num("PLATFORM_BACKUP_KEEP_DAILY", 7), num("PLATFORM_BACKUP_KEEP_WEEKLY", 4), num("PLATFORM_BACKUP_KEEP_MONTHLY", 3)},
		Version:      str("PICOPAAS_VERSION", "dev"),
		Platform:     str("PLATFORM_BACKUP_ENABLED", "1") == "1", PlatformEvery: time.Duration(num("PLATFORM_BACKUP_INTERVAL_HOURS", 24)) * time.Hour,
		Hour: num("BACKUP_SCHEDULE_HOUR", 3), AtOnce: num("BACKUP_MAX_CONCURRENT", 2), Every: seconds("BACKUP_TICK_SECONDS", 60), Deadline: seconds("BACKUP_JOB_DEADLINE_SECONDS", 1800),
		KeepDeleted: time.Duration(num("BACKUP_DELETED_RETENTION_DAYS", 14)) * 24 * time.Hour, SweepEvery: time.Duration(num("BACKUP_SWEEP_MINUTES", 10)) * time.Minute,
		QueuedMost: seconds("BACKUP_QUEUED_MAX_SECONDS", 12*3600), OrphanAge: seconds("BACKUP_ORPHAN_MIN_AGE_SECONDS", 900), UploadAge: seconds("BACKUP_STALE_UPLOAD_SECONDS", 24*3600),
		SweepMost: num("BACKUP_SWEEP_LIMIT", 50), UploadKiB: num("BACKUP_UPLOAD_LIMIT_KIB", 2048), VolumeUploadKiB: num("BACKUP_VOLUME_UPLOAD_LIMIT_KIB", 2048),
		ExportFor: seconds("BACKUP_EXPORT_TTL_SECONDS", 3600), SignRegion: str("BACKUP_REGION", "us-east-1"), RestoresPerDay: num("OWNER_RESTORES_PER_DAY", 3),
		BucketMost: int64(num("BACKUP_BUCKET_MAX_BYTES", 512<<20)), VolumeExportMost: int64(num("BACKUP_VOLUME_EXPORT_MAX_BYTES", 1<<30)),
		MeasureEvery: seconds("VOLUME_STAT_INTERVAL_SECONDS", 900), MeasureDeadline: seconds("VOLUME_STAT_DEADLINE_SECONDS", 120)}
	if provider == "generic" && w.Backup.Region == "" { // Garage takes no other
		w.Backup.SignRegion = w.Storage.Region
	}
	if w.Backup.Every <= 0 || w.Backup.SweepEvery <= 0 {
		return w, fmt.Errorf("BACKUP_TICK_SECONDS and BACKUP_SWEEP_MINUTES must be at least 1")
	}
	return w, nil
}
