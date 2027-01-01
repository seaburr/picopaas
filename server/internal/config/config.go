// Package config reads the process environment. Names and defaults are those of app/config.py; only what the ported
// routes use is here, and the rest arrives with the code that needs it.
package config

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
)

const (
	devSecretKey = "dev-insecure-secret-key-do-not-use-outside-dev"

	LoginEmailMaxFails = 10
	LoginWindow        = 15 * 60
	RegisterWindow     = 60 * 60
	KeyMinuteWindow    = 60
	KeyHourWindow      = 60 * 60
	InvalidKeyRetain   = 60 * 60
	InviteAcceptWindow = 60 * 60
	KaisenUploadMax    = 30 // uploads per hour, refused ones too, for each user, project and address
	RootKeyWindow      = 15 * 60
	RootKeyMin         = 32

	HookWindow        = 60 // deploy hooks, in seconds
	HookInvalidWindow = 10 * 60
	SleepMax          = 10 // sleep and wake calls per app and hour (K235)
	NotifyTestMax     = 5  // test messages per user and hour
	RegistryLoginMax  = 30 // registry logins that a user may send per hour
	HourWindow        = 60 * 60

	JobDeadlineMax = 3600 // seconds that a run may ask for
	RunsKept       = 30   // per app

	InviteTTLDays = 7

	BannerTextMax = 500

	DefaultCPURequestM  = 64
	DefaultMemRequestMi = 128
	CPUMinM, MemMinMi   = 10, 32
	OwnerCPUMinM        = 50
	OwnerMemMinMi       = 64
	OwnerEphemeralMinMi = 64
	OwnerStorageMinMB   = 1
	VolumeDefaultGi     = 1
	VolumeDefaultMount  = "/data"

	OwnerVolumeMemMinMi, OwnerVolumeEphemeralMinMi = 128, 128
	OverrideEphemeralMinMi                         = 64
	OverrideVolumeMinGi                            = 1

	StaticAssetMaxAge = 31536000
	StaticOtherMaxAge = 3600
)

// Config is the server's configuration.
type Config struct {
	Environment   string
	Dev           bool
	CloudProvider string
	DatabaseURL   string
	FernetKey     string
	FernetOld     []string
	SecretKey     string

	AppDomain, PlatformHost, ApexHost string
	LegacyHosts                       []string

	CustomDomains                bool
	CNAMETarget, ChallengeLabel  string
	DBConnections, PGConnections int

	DBPoolSize, DBMaxOverflow, DBPoolRecycle int

	RateLimit                                    bool
	LoginIPMaxFails, RegisterIPMax               int
	KeyRatePerMinute, KeyRatePerHour             int
	InvalidKeyIPPerMinute, InvalidKeyIPPerHour   int
	MaxActiveAPIKeys                             int
	MaxAppsPerUser, AdminDefaultAppLimit         int
	MaxAppsPerAdmin, AdminKeyStopsPerHour        int
	CPULimitM, MemLimitMi, EphemeralMi           int
	EgressMbit, MaxReplicas                      int
	ImageBytes, DBQuotaBytes, StorageQuotaBytes  int
	VolumesEnabled                               bool
	VolumeMaxGi, OverrideVolumeMaxGi, VolumesMax int
	BackupsOn, BackupDefaultOn                   bool // BackupsOn: the switch alone; Work.Backups says whether they can run
	MetricPoints, WiringPoints                   int  // samples that an app keeps, and that its wiring page shows
	BackupPerApp, BackupTotal, BackupOverride    int
	BackupExportsPerHour                         int
	KaisenEnabled, KaisenUploads, KaisenWebBlock bool
	Patience                                     Patience
	NodeCPUM, NodeMemMi                          int // what one node can schedule: the ceilings of the ceilings
	LogLevel                                     slog.Level
	KaisenBuildsMax, KaisenBundleMax             int    // builds in a project, downloads of code from one address per hour
	KaisenImages                                 string // address of the image service
	KaisenRuntime                                string // the image that previews run on; empty means there are none
	KaisenImproveMax                             int    // presses of Improve brief in an hour, for each user
	PublicPagesIndexable, HolidaySnow            bool
	ProjectAppLimit, MaxProjectsPerUser          int
	MaxProjectMembers, MaxPendingInvites         int
	InviteAcceptMax, RootKeyMaxFails             int
	OwnerChangesPerHour                          int
	NotifyThrottleMinutes, NotifyMaxChannels     int
	PublicURL                                    string // of the platform
	HookIPMax, HookInvalidMax, HookTokenMax      int    // calls of deploy hooks: per minute, unknown tokens per 10 minutes, per minute
	JobsMax, JobMinMinutes, JobSpread            int    // scheduled jobs per app, the shortest gap, how many minutes their starts spread over
	RunsMaxActive, RunsPerDay                    int    // on the platform, per app
	MaxNodes, ManagedDBDiskMB                    any    // numbers for the health page to show, or nil
	RootKey, MetricsToken                        string
	PlatformName, BlogURL                        string
	SEOMaxAge                                    int // seconds, for what search engines read
	Cluster                                      Cluster
	Work                                         Work
	StorageConfigured                            bool
	StorageProviderErr                           error
}

// CookieName: the __Host- prefix stops sibling tenant subdomains from planting a session cookie.
func (c *Config) CookieName() string {
	if c.Dev {
		return "session"
	}
	return "__Host-session"
}

// Load reads the configuration with getenv (os.Getenv outside tests).
func Load(getenv func(string) string) (*Config, error) {
	var bad error
	str := func(k, def string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return def
	}
	digits := func(k string) any {
		if n, err := strconv.ParseUint(getenv(k), 10, 63); err == nil {
			return int64(n)
		}
		return nil
	}
	num := func(k string, def int) int {
		v := getenv(k)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil && bad == nil {
			bad = fmt.Errorf("%s must be a whole number (got %q)", k, v)
		}
		return n
	}
	on := func(k, def string) bool { return str(k, def) == "1" }
	list := func(k string) (out []string) {
		for p := range strings.SplitSeq(getenv(k), ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}

	c := &Config{
		Environment:   str("ENVIRONMENT", "dev"),
		CloudProvider: strings.ToLower(strings.TrimSpace(str("CLOUD_PROVIDER", "digitalocean"))),
		DatabaseURL:   str("DATABASE_URL", "sqlite:///./data/picopaas.db"),
		FernetOld:     list("FERNET_KEYS_PREVIOUS"),
		AppDomain:     str("APP_DOMAIN", "picopaas.xyz"),
		PlatformHost:  strings.ToLower(str("PLATFORM_HOST", "platform.picopaas.xyz")),
		ApexHost:      strings.ToLower(str("APEX_HOST", "picopaas.xyz")),

		DBPoolSize: num("DB_POOL_SIZE", 5), DBMaxOverflow: num("DB_MAX_OVERFLOW", 5), DBPoolRecycle: num("DB_POOL_RECYCLE", 1800),

		RateLimit:       str("RATE_LIMIT_ENABLED", "1") != "0",
		LoginIPMaxFails: num("LOGIN_IP_MAX_FAILS", 30), RegisterIPMax: num("REGISTER_IP_MAX", 10),
		KeyRatePerMinute: num("API_KEY_RATE_PER_MINUTE", 120), KeyRatePerHour: num("API_KEY_RATE_PER_HOUR", 3000),
		InvalidKeyIPPerMinute: num("INVALID_API_KEY_IP_MAX_PER_MINUTE", 30), InvalidKeyIPPerHour: num("INVALID_API_KEY_IP_MAX_PER_HOUR", 300),
		MaxActiveAPIKeys: num("MAX_ACTIVE_API_KEYS_PER_USER", 25),
		MaxAppsPerUser:   num("MAX_APPS_PER_USER", 5), AdminDefaultAppLimit: num("ADMIN_DEFAULT_APP_LIMIT", 5),
		MaxAppsPerAdmin: num("MAX_APPS_PER_ADMIN", 10), AdminKeyStopsPerHour: num("ADMIN_KEY_STOP_ACTIONS_PER_HOUR", 10),
		CPULimitM: num("DEFAULT_CPU_LIMIT_M", 200), MemLimitMi: num("DEFAULT_MEM_LIMIT_MI", 384), EphemeralMi: num("EPHEMERAL_LIMIT_MI", 250),
		EgressMbit: num("EGRESS_BANDWIDTH_MBIT", 20), MaxReplicas: num("MAX_REPLICAS", 3),
		ImageBytes: num("MAX_IMAGE_SIZE_BYTES", 512<<20), DBQuotaBytes: num("DB_QUOTA_BYTES", 50<<20), StorageQuotaBytes: num("STORAGE_QUOTA_BYTES", 100<<20),
		VolumesEnabled: on("VOLUMES_ENABLED", "0"),
		VolumeMaxGi:    num("VOLUME_MAX_GI", 1), OverrideVolumeMaxGi: num("OVERRIDE_VOLUME_MAX_GI", 10), VolumesMax: num("VOLUMES_MAX_TOTAL", 10),
		BackupsOn: str("BACKUPS_ENABLED", "0") == "1", BackupDefaultOn: on("BACKUP_DEFAULT_ENABLED", "0"),
		MaxNodes: digits("MAX_NODES"), ManagedDBDiskMB: digits("MANAGED_DB_DISK_MB"),
		MetricPoints: num("METRICS_RETENTION_POINTS", 180), WiringPoints: num("WIRING_SERIES_POINTS", 30),
		BackupPerApp: num("BACKUP_MAX_BYTES_PER_APP", 2<<30), BackupTotal: num("BACKUP_MAX_BYTES_TOTAL", 100<<30),
		BackupOverride: num("BACKUP_OVERRIDE_MAX_BYTES_PER_APP", 10<<30), BackupExportsPerHour: num("BACKUP_EXPORT_MAX_PER_HOUR", 3),
		KaisenEnabled: on("KAISEN_ENABLED", "1"), KaisenUploads: on("KAISEN_UPLOADS_ENABLED", "1"),
		KaisenWebBlock:       on("KAISEN_WEB_BLOCKED_WITH_APP_CREDENTIALS", "1"),
		PublicPagesIndexable: on("PUBLIC_PAGES_INDEXABLE", "0"), HolidaySnow: on("HOLIDAY_SNOW", "1"),
	}
	c.ProjectAppLimit, c.MaxProjectsPerUser = num("PROJECT_DEFAULT_APP_LIMIT", 3), num("MAX_PROJECTS_PER_USER", 5)
	c.MaxProjectMembers, c.MaxPendingInvites = num("MAX_PROJECT_MEMBERS", 10), num("MAX_PENDING_INVITES_PER_PROJECT", 20)
	c.KaisenRuntime = strings.TrimSpace(getenv("KAISEN_RUNTIME_IMAGE"))
	c.KaisenImproveMax = num("KAISEN_IMPROVE_RATE_MAX", 10)
	c.KaisenImages = strings.TrimRight(cmp.Or(getenv("KAISEN_IMGPROC_URL"), "http://kaisen-imgproc:8080"), "/")
	c.KaisenBuildsMax, c.KaisenBundleMax = num("KAISEN_MAX_BUILDS_PER_PROJECT", 20), num("KAISEN_BUNDLE_FETCH_MAX", 120)
	c.InviteAcceptMax, c.RootKeyMaxFails = num("INVITE_ACCEPT_MAX", 20), num("ROOT_KEY_MAX_FAILS", 5)
	c.OwnerChangesPerHour = num("OWNER_RESOURCE_CHANGES_PER_HOUR", 12)
	c.NotifyThrottleMinutes, c.NotifyMaxChannels = num("NOTIFY_THROTTLE_MINUTES", 10), num("NOTIFY_MAX_CHANNELS_PER_APP", 3)
	c.PublicURL = cmp.Or(strings.TrimRight(strings.TrimSpace(getenv("PLATFORM_PUBLIC_URL")), "/"), "https://"+c.PlatformHost)
	c.HookIPMax, c.HookInvalidMax, c.HookTokenMax = num("DEPLOY_HOOK_IP_MAX", 30), num("DEPLOY_HOOK_INVALID_MAX", 10), num("DEPLOY_HOOK_TOKEN_MAX", 12)
	c.JobsMax, c.JobMinMinutes, c.JobSpread = num("JOBS_MAX_PER_APP", 3), num("JOB_MIN_INTERVAL_MINUTES", 5), num("JOBS_JITTER_MINUTES", 10)
	c.RunsMaxActive, c.RunsPerDay = num("JOBS_MAX_ACTIVE_CLUSTER", 3), num("RUN_MAX_PER_DAY", 30)
	c.RootKey = strings.TrimSpace(getenv("ROOT_MANAGEMENT_KEY"))
	c.MetricsToken, c.PlatformName = getenv("METRICS_TOKEN"), str("PLATFORM_NAME", "PicoPaaS")
	c.BlogURL, c.SEOMaxAge = strings.TrimRight(getenv("BLOG_URL"), "/"), num("SEO_FILE_MAX_AGE_S", 3600)
	if c.RootKey != "" && len(c.RootKey) < RootKeyMin {
		return nil, fmt.Errorf("ROOT_MANAGEMENT_KEY must be at least %d characters; unset it to turn the root route off", RootKeyMin)
	}
	c.CustomDomains = str("CUSTOM_DOMAINS_ENABLED", "1") != "0"
	c.CNAMETarget, c.ChallengeLabel = str("CUSTOM_DOMAIN_CNAME_TARGET", "lb."+c.AppDomain), str("CUSTOM_DOMAIN_CHALLENGE_LABEL", "_picopaas-challenge")
	c.DBConnections, c.PGConnections = num("MAX_DB_USER_CONNECTIONS", 10), num("PG_MAX_DB_USER_CONNECTIONS", 5)
	c.VolumeMaxGi = min(c.VolumeMaxGi, c.OverrideVolumeMaxGi) // what users may ask for never exceeds what an admin may give
	var err error
	if c.Cluster, err = loadCluster(str, num, list); err != nil {
		return nil, err
	}
	if c.Patience, err = loadPatience(getenv); err != nil {
		return nil, err
	}
	c.NodeCPUM, c.NodeMemMi = num("NODE_CPU_CAP_M", 1500), num("NODE_MEM_CAP_MI", 2560)
	if err := c.LogLevel.UnmarshalText([]byte(strings.NewReplacer("WARNING", "WARN", "CRITICAL", "ERROR+4").Replace(strings.ToUpper(str("LOG_LEVEL", "INFO"))))); err != nil {
		return nil, fmt.Errorf("LOG_LEVEL must be DEBUG, INFO, WARNING, ERROR or CRITICAL (got %q)", getenv("LOG_LEVEL"))
	}
	if c.Work, err = loadWork(c.CloudProvider, str, num); err != nil {
		return nil, err
	}
	if bad != nil {
		return nil, bad
	}
	c.Dev = c.Environment == "dev"
	for _, h := range list("LEGACY_HOSTS") {
		c.LegacyHosts = append(c.LegacyHosts, strings.ToLower(h))
	}

	// FERNET_KEY is the only required secret; SECRET_KEY is derived from it unless set.
	c.FernetKey = getenv("FERNET_KEY")
	switch {
	case getenv("SECRET_KEY") != "":
		c.SecretKey = getenv("SECRET_KEY")
	case c.FernetKey != "":
		c.SecretKey = DeriveSecretKey(c.FernetKey)
	default:
		c.SecretKey = devSecretKey
	}
	if c.FernetKey == "" {
		if !c.Dev {
			return nil, fmt.Errorf("FERNET_KEY must be set when ENVIRONMENT != 'dev' (current: %q)", c.Environment)
		}
		sum := sha256.Sum256([]byte(devSecretKey))
		c.FernetKey = base64.URLEncoding.EncodeToString(sum[:])
	}

	switch c.CloudProvider {
	case "digitalocean", "generic":
		c.StorageConfigured = c.Work.Storage.complete(c.CloudProvider)
	case "aws", "gcp":
		c.StorageProviderErr = fmt.Errorf("CLOUD_PROVIDER %s has no object store yet", c.CloudProvider)
	default:
		return nil, fmt.Errorf("CLOUD_PROVIDER must be one of digitalocean, aws, gcp, generic (got %q)", c.CloudProvider)
	}
	return c, nil
}

// DeriveSecretKey is the session and HMAC signing key derived from the platform key.
func DeriveSecretKey(fernetKey string) string {
	m := hmac.New(sha256.New, []byte(fernetKey))
	m.Write([]byte("picopaas-jwt-signing-v1"))
	return hex.EncodeToString(m.Sum(nil))
}
