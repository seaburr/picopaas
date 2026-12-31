// Package settings is the admin settings registry: a typed default from config, overridden by a platform_settings row.
// Port of app/platform_settings.py. registry.json (labels, bounds, page layout) is generated from it by gen_golden.py.
package settings

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Settings reads settings through a short cache, so other replicas see a change within a few seconds.
type Settings struct {
	TTL time.Duration // how long the cache lasts

	db       *store.DB
	defaults map[string]any // int, bool or string: the type of the setting
	node     map[string]int // the maxima that depend on the size of a node

	mu     sync.Mutex
	loaded time.Time
	rows   map[string]string
}

// New builds the registry from c.
func New(db *store.DB, c *config.Config) *Settings {
	return &Settings{TTL: 5 * time.Second, db: db, defaults: Defaults(c), node: map[string]int{
		"cpu_limit_max_m": c.NodeCPUM, "default_cpu_limit_m": c.NodeCPUM, "mem_limit_max_mi": c.NodeMemMi, "default_mem_limit_mi": c.NodeMemMi}}
}

// Defaults is every setting with its default value.
func Defaults(c *config.Config) map[string]any {
	const mib = 1 << 20
	return map[string]any{
		"cpu_limit_max_m": 1000, "mem_limit_max_mi": 2048, "override_db_connections_max": 25, "override_ephemeral_max_mi": 2048,
		"override_db_quota_max_mb": 1024, "override_storage_quota_max_mb": 51200, "override_image_size_max_mb": 2048,
		"override_egress_max_mbit": 160, "override_volume_max_gi": c.OverrideVolumeMaxGi, "max_replicas": c.MaxReplicas,
		"default_cpu_limit_m": c.CPULimitM, "default_mem_limit_mi": c.MemLimitMi, "default_ephemeral_mi": c.EphemeralMi,
		"default_image_size_mb": c.ImageBytes / mib, "default_db_quota_mb": c.DBQuotaBytes / mib,
		"default_storage_quota_mb": c.StorageQuotaBytes / mib, "default_egress_mbit": c.EgressMbit,
		"volume_max_gi": c.VolumeMaxGi, "volumes_max_total": c.VolumesMax,
		"max_apps_per_user": c.MaxAppsPerUser, "default_app_limit": 1,
		"max_apps_per_admin": c.MaxAppsPerAdmin, "admin_default_app_limit": c.AdminDefaultAppLimit,
		"backup_max_bytes_total": c.BackupTotal, "backup_max_bytes_per_app": c.BackupPerApp,
		"backup_override_max_bytes_per_app": c.BackupOverride, "backup_max_held_per_app": 14, "backup_manual_per_hour": 1,
		"backup_export_max_per_hour": c.BackupExportsPerHour, "backups_enabled_default": c.BackupDefaultOn,
		"kaisen_enabled": c.KaisenEnabled, "kaisen_uploads_enabled": c.KaisenUploads,
		"admin_key_stop_actions_per_hour": c.AdminKeyStopsPerHour, "abuse_contact_email": "",
		"public_pages_indexable": c.PublicPagesIndexable, "holiday_snow": c.HolidaySnow,
		"kaisen_web_blocked_with_app_credentials": c.KaisenWebBlock,
	}
}

type held struct{}

// Hold reads the settings now and has everything that uses the returned context see these values. A request that needs
// settings inside a transaction must do this before it: reading them there would wait for a second connection, which on a
// busy server may never come free.
func (s *Settings) Hold(ctx context.Context) context.Context {
	return context.WithValue(ctx, held{}, s.overrides(ctx))
}

func (s *Settings) overrides(ctx context.Context) map[string]string {
	if rows, ok := ctx.Value(held{}).(map[string]string); ok {
		return rows
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows != nil && time.Since(s.loaded) < s.TTL {
		return s.rows
	}
	rows, err := s.load(ctx)
	if err != nil { // behave as if nothing is overridden
		slog.Warn("platform settings are unreadable; using defaults", "err", err)
		rows = map[string]string{}
	}
	s.rows, s.loaded = rows, time.Now()
	return rows
}

func (s *Settings) load(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT `key`, value FROM platform_settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// Get returns a setting's effective value: int, bool or string.
func (s *Settings) Get(ctx context.Context, key string) any {
	switch s.defaults[key].(type) {
	case int:
		return s.Int(ctx, key)
	case bool:
		return s.Bool(ctx, key)
	}
	return s.Str(ctx, key)
}

// Str returns a text setting; like Int it panics on a wrong key.
func (s *Settings) Str(ctx context.Context, key string) string {
	def := s.defaults[key].(string)
	if raw, ok := s.overrides(ctx)[key]; ok {
		return raw
	}
	return def
}

// Raw returns a stored row that isn't a registered setting (the banner's), and whether there is one.
func (s *Settings) Raw(ctx context.Context, key string) (string, bool) {
	v, ok := s.overrides(ctx)[key]
	return v, ok
}

// Int returns a whole-number setting. An unknown key or the wrong type is a programming error and panics.
func (s *Settings) Int(ctx context.Context, key string) int {
	def := s.defaults[key].(int)
	if raw, ok := s.overrides(ctx)[key]; ok {
		if n, err := strconv.Atoi(raw); err == nil {
			return n
		}
	}
	return def
}

// Bool returns an on/off setting; like Int it panics on a wrong key.
func (s *Settings) Bool(ctx context.Context, key string) bool {
	def := s.defaults[key].(bool)
	if raw, ok := s.overrides(ctx)[key]; ok {
		return raw == "1"
	}
	return def
}
