// Package resources works out what an app may use: the platform defaults, what an administrator set for it, and what its
// owner chose below that. Port of app/resources.py.
package resources

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Limits are the resources of one app.
type Limits struct {
	CPURequestM, CPULimitM, MemRequestMi, MemLimitMi, EphemeralMi int64
	DBConnections, DBQuotaMB, StorageQuotaMB, ImageMB, EgressMbit int64
}

func (l *Limits) json() pyjson.Obj {
	return pyjson.Obj{{K: "cpu_request_m", V: l.CPURequestM}, {K: "cpu_limit_m", V: l.CPULimitM}, {K: "mem_request_mi", V: l.MemRequestMi},
		{K: "mem_limit_mi", V: l.MemLimitMi}, {K: "ephemeral_limit_mi", V: l.EphemeralMi}, {K: "db_max_connections", V: l.DBConnections},
		{K: "db_quota_mb", V: l.DBQuotaMB}, {K: "storage_quota_mb", V: l.StorageQuotaMB}, {K: "image_size_mb", V: l.ImageMB}, {K: "egress_mbit", V: l.EgressMbit}}
}

// Override is a limit that an administrator can set for one app.
type Override struct {
	Key     string
	Pod     bool // part of the pod: changing it restarts the app
	Min     int64
	Ceiling string // the setting that caps it
	Of      func(*store.App) *sql.NullInt64
}

// Max is the highest value the API reads; the ceiling, which can change, is checked after that.
func (o *Override) Max(set *settings.Settings) int64 {
	if o.Key == "db_max_connections" {
		return 25
	}
	return set.Max(o.Ceiling)
}

// Overrides are all of them, in the order of the audit log's lines.
var Overrides = []Override{
	{"cpu_request_m", true, config.CPUMinM, "cpu_limit_max_m", func(a *store.App) *sql.NullInt64 { return &a.CPURequestM }},
	{"cpu_limit_m", true, config.CPUMinM, "cpu_limit_max_m", func(a *store.App) *sql.NullInt64 { return &a.CPULimitM }},
	{"mem_request_mi", true, config.MemMinMi, "mem_limit_max_mi", func(a *store.App) *sql.NullInt64 { return &a.MemRequestMi }},
	{"mem_limit_mi", true, config.MemMinMi, "mem_limit_max_mi", func(a *store.App) *sql.NullInt64 { return &a.MemLimitMi }},
	{"ephemeral_limit_mi", true, config.OverrideEphemeralMinMi, "override_ephemeral_max_mi", func(a *store.App) *sql.NullInt64 { return &a.EphemeralMi }},
	{"egress_mbit", true, 1, "override_egress_max_mbit", func(a *store.App) *sql.NullInt64 { return &a.EgressMbit }},
	{"db_max_connections", false, 1, "override_db_connections_max", func(a *store.App) *sql.NullInt64 { return &a.DBConnections }},
	{"db_quota_mb", false, 1, "override_db_quota_max_mb", func(a *store.App) *sql.NullInt64 { return &a.DBQuotaMB }},
	{"storage_quota_mb", false, 1, "override_storage_quota_max_mb", func(a *store.App) *sql.NullInt64 { return &a.StorageQuotaMB }},
	{"image_size_mb", false, 1, "override_image_size_max_mb", func(a *store.App) *sql.NullInt64 { return &a.ImageMB }},
}

// OverrideText is the audit log's form of them.
func OverrideText(a *store.App) string {
	parts := make([]string, len(Overrides))
	for i, o := range Overrides {
		parts[i] = o.Key + "=None"
		if v := *o.Of(a); v.Valid {
			parts[i] = fmt.Sprintf("%s=%d", o.Key, v.Int64)
		}
	}
	return strings.Join(parts, ",")
}

// choice is a limit that the owner can lower.
type choice struct {
	key         string
	floor       int64
	withVolume  int64 // the floor of an app with a volume, so that its backup, which runs within the same limits, fits
	of          func(*Limits) *int64
	own         func(*store.App) *sql.NullInt64
	label, unit string
}

var choices = []choice{
	{"cpu_limit_m", config.OwnerCPUMinM, 0, func(l *Limits) *int64 { return &l.CPULimitM }, func(a *store.App) *sql.NullInt64 { return &a.OwnerCPUM }, "CPU", "m"},
	{"mem_limit_mi", config.OwnerMemMinMi, config.OwnerVolumeMemMinMi, func(l *Limits) *int64 { return &l.MemLimitMi }, func(a *store.App) *sql.NullInt64 { return &a.OwnerMemMi }, "Memory", "MiB"},
	{"ephemeral_limit_mi", config.OwnerEphemeralMinMi, config.OwnerVolumeEphemeralMinMi, func(l *Limits) *int64 { return &l.EphemeralMi }, func(a *store.App) *sql.NullInt64 { return &a.OwnerEphemeralMi }, "Scratch disk", "MiB"},
	{"storage_quota_mb", config.OwnerStorageMinMB, 0, func(l *Limits) *int64 { return &l.StorageQuotaMB }, func(a *store.App) *sql.NullInt64 { return &a.OwnerStorageMB }, "Storage", "MB"},
}

func (c *choice) volumeFloor(a *store.App) int64 {
	if a.VolumeGi.Valid {
		return c.withVolume
	}
	return 0
}

// lowest is the least an owner can choose. It never exceeds what the app may have, or a low limit would make it unsavable.
func (c *choice) lowest(a *store.App, most int64) int64 {
	return min(max(c.floor, c.volumeFloor(a)), most)
}

// Floors are the least that an app's owner can choose.
func Floors(a *store.App, ceilings Limits) (l Limits) {
	for _, c := range choices {
		*c.of(&l) = c.lowest(a, *c.of(&ceilings))
	}
	return l
}

// Rules are the limits of this platform.
type Rules struct {
	Config   *config.Config
	Settings *settings.Settings
}

func or(v sql.NullInt64, def int64) int64 {
	if v.Int64 != 0 {
		return v.Int64
	}
	return def
}

// Ceilings is what the app may have at most: the defaults and an administrator's changes, without the owner's choices.
func (r *Rules) Ceilings(ctx context.Context, a *store.App) Limits {
	def := func(v sql.NullInt64, key string) int64 { return or(v, int64(r.Settings.Int(ctx, key))) }
	conns := r.Config.DBConnections
	if a.Engine == "pg" {
		conns = r.Config.PGConnections
	}
	l := Limits{CPULimitM: def(a.CPULimitM, "default_cpu_limit_m"), MemLimitMi: def(a.MemLimitMi, "default_mem_limit_mi"),
		EphemeralMi: def(a.EphemeralMi, "default_ephemeral_mi"), DBConnections: or(a.DBConnections, int64(conns)),
		DBQuotaMB: def(a.DBQuotaMB, "default_db_quota_mb"), StorageQuotaMB: def(a.StorageQuotaMB, "default_storage_quota_mb"),
		ImageMB: def(a.ImageMB, "default_image_size_mb"), EgressMbit: def(a.EgressMbit, "default_egress_mbit")}
	l.CPURequestM = min(or(a.CPURequestM, config.DefaultCPURequestM), l.CPULimitM)
	l.MemRequestMi = min(or(a.MemRequestMi, config.DefaultMemRequestMi), l.MemLimitMi)
	return l
}

// Effective is what the app really gets: the owner's choices, never above the ceilings.
func (r *Rules) Effective(ctx context.Context, a *store.App) Limits {
	l := r.Ceilings(ctx, a)
	for _, c := range choices {
		if own, v := c.own(a).Int64, c.of(&l); own != 0 { // a volume added later lifts a choice that is now too low
			*v = min(max(own, c.volumeFloor(a)), *v)
		}
	}
	l.CPURequestM, l.MemRequestMi = min(l.CPURequestM, l.CPULimitM), min(l.MemRequestMi, l.MemLimitMi)
	return l
}

// Nullable is the JSON form of a nullable whole number.
func Nullable(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

// controls describes the owner's sliders.
func controls(a *store.App, most, now Limits) pyjson.Obj {
	out := make(pyjson.Obj, len(choices))
	for i, c := range choices {
		out[i].K = c.key
		if c.key == "storage_quota_mb" && !a.WantStorage {
			continue
		}
		top := *c.of(&most)
		out[i].V = pyjson.Obj{{K: "value", V: *c.of(&now)}, {K: "owner", V: Nullable(*c.own(a))}, {K: "min", V: c.lowest(a, top)}, {K: "max", V: top}}
	}
	return out
}

// Describe is an app's `resources` in the API, and whether it may use more than the platform's defaults.
func (r *Rules) Describe(ctx context.Context, a *store.App) (out pyjson.Obj, exceeds bool) {
	most, now, def := r.Ceilings(ctx, a), r.Effective(ctx, a), r.Ceilings(ctx, &store.App{Engine: a.Engine})
	exceeds = most.CPULimitM > def.CPULimitM || most.MemLimitMi > def.MemLimitMi || most.EphemeralMi > def.EphemeralMi
	admin, changed := make(pyjson.Obj, len(Overrides)), false
	for i, o := range Overrides {
		v := *o.Of(a)
		admin[i] = pyjson.KV{K: o.Key, V: Nullable(v)}
		changed = changed || v.Valid
	}
	return append(now.json(), pyjson.Obj{{K: "overridden", V: changed}, {K: "exceeds_platform_caps", V: exceeds}, {K: "defaults", V: def.json()},
		{K: "controls", V: controls(a, most, now)}, {K: "admin_values", V: admin}}...), exceeds
}

// Changes are limits that an owner sends, by name. One that isn't there stays as it is; null means all the app may have.
type Changes map[string]sql.NullInt64

// Problem is what is wrong with one of them.
type Problem struct{ Key, Message string }

// Check returns the changes that are outside the allowed range. used is the size of the app's bucket in bytes.
func (r *Rules) Check(ctx context.Context, a *store.App, c Changes, used int64) (out []Problem) {
	most := r.Ceilings(ctx, a)
	for _, ch := range choices {
		v := c[ch.key]
		if !v.Valid {
			continue
		}
		top := *ch.of(&most)
		low := ch.lowest(a, top)
		usedMB := (used + 1<<20 - 1) >> 20
		switch {
		case ch.key == "storage_quota_mb" && !a.WantStorage:
			out = append(out, Problem{ch.key, "This app has no storage bucket, so there is no storage limit to set."})
		case v.Int64 < low || v.Int64 > top:
			why := ""
			if v.Int64 < low && ch.volumeFloor(a) != 0 {
				why = " Apps with a persistent volume need this much so their backups can run."
			}
			out = append(out, Problem{ch.key, fmt.Sprintf("%s must be between %d and %d %s.%s", ch.label, low, top, ch.unit, why)})
		case ch.key == "storage_quota_mb" && usedMB > v.Int64:
			out = append(out, Problem{ch.key, fmt.Sprintf("%s is already using %d %s. Free space first, or choose at least %d %s so the bucket doesn't turn read-only.",
				ch.label, usedMB, ch.unit, usedMB, ch.unit)})
		}
	}
	return out
}

// Apply stores checked changes in a. All the app may have is stored as null, so it keeps up when an administrator raises
// that. restarts and quota report whether what the app really gets has changed.
func (r *Rules) Apply(ctx context.Context, a *store.App, c Changes) (restarts, quota bool) {
	before, most := r.Effective(ctx, a), r.Ceilings(ctx, a)
	for _, ch := range choices {
		if v, sent := c[ch.key]; sent {
			if v.Int64 >= *ch.of(&most) {
				v = sql.NullInt64{}
			}
			*ch.own(a) = v
		}
	}
	after := r.Effective(ctx, a)
	quota = before.StorageQuotaMB != after.StorageQuotaMB
	before.StorageQuotaMB = after.StorageQuotaMB
	return before != after, quota
}

// ChoiceText is the audit log's form of what an owner chose.
func ChoiceText(a *store.App) string {
	parts := make([]string, len(choices))
	for i, ch := range choices {
		parts[i] = ch.key + "=None"
		if v := *ch.own(a); v.Valid {
			parts[i] = fmt.Sprintf("%s=%d", ch.key, v.Int64)
		}
	}
	return strings.Join(parts, ",")
}

// ChoiceKeys are the names of the limits that an owner can choose.
func ChoiceKeys() []string {
	out := make([]string, len(choices))
	for i, ch := range choices {
		out[i] = ch.key
	}
	return out
}
