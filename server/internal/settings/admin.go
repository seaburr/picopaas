package settings

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Setting is what the admin page shows about one setting, and its bounds.
type Setting struct {
	Key, Label, Description, Group, Type, Unit string
	Min, Max                                   *int
	MaxReason                                  string `json:"max_reason"`
	Row                                        string
	RowLabel                                   string `json:"row_label"`
	Column                                     string
	CeilingKey                                 *string `json:"ceiling_key"`
	DefaultKey                                 *string `json:"default_key"`
}

//go:embed registry.json
var registryJSON []byte

var registry, byKey = func() ([]Setting, map[string]*Setting) {
	var list []Setting
	if err := json.Unmarshal(registryJSON, &list); err != nil {
		panic(err)
	}
	m := map[string]*Setting{}
	for i := range list {
		m[list[i].Key] = &list[i]
	}
	return list, m
}()

// Known reports whether key is a registered setting.
func Known(key string) bool { return byKey[key] != nil }

// Max is the highest value a whole-number setting can ever have, and Unit what it counts. Like Int they panic on a wrong key.
func (s *Settings) Max(key string) int64 { return int64(*s.most(byKey[key])) }
func Unit(key string) string             { return byKey[key].Unit }

func (s *Settings) most(m *Setting) *int {
	if n, ok := s.node[m.Key]; ok {
		return &n
	}
	return m.Max
}

const abuseEmailMax = 254

// Conservative on purpose: the value goes into a mailto: link and security.txt.
var emailRE = regexp.MustCompile(`^[A-Za-z0-9._+-]+@[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)+$`)

// check returns what is wrong with a new value, or "". The highest one is most.
func (s *Setting) check(v any, most *int) string {
	switch s.Type {
	case "bool":
		if _, ok := v.(bool); !ok {
			return "must be true or false"
		}
		return ""
	case "str":
		t, ok := v.(string)
		if !ok {
			return "must be text"
		}
		if t != "" && (utf8.RuneCountInString(t) > abuseEmailMax || !emailRE.MatchString(t)) {
			return "must be an email address (or empty)"
		}
		return ""
	}
	n := new(big.Int)
	switch x := v.(type) {
	case int64:
		n.SetInt64(x)
	case *big.Int:
		n = x
	default:
		return "must be a whole number"
	}
	if s.Min != nil && n.Cmp(big.NewInt(int64(*s.Min))) < 0 {
		return fmt.Sprintf("must be at least %d", *s.Min)
	}
	if most != nil && n.Cmp(big.NewInt(int64(*most))) > 0 {
		msg := fmt.Sprintf("must be at most %d %s", *most, s.Unit)
		if s.MaxReason != "" {
			msg += " (" + s.MaxReason + ")"
		}
		return msg
	}
	return ""
}

// perApp are the defaults that have a per-app override ceiling, in the order their errors are listed.
var perApp = [][2]string{
	{"default_cpu_limit_m", "cpu_limit_max_m"}, {"default_mem_limit_mi", "mem_limit_max_mi"},
	{"default_ephemeral_mi", "override_ephemeral_max_mi"}, {"default_image_size_mb", "override_image_size_max_mb"},
	{"default_db_quota_mb", "override_db_quota_max_mb"}, {"default_storage_quota_mb", "override_storage_quota_max_mb"},
	{"default_egress_mbit", "override_egress_max_mbit"},
}

func invariants(v map[string]any, overrideChanged bool) []string {
	var errs []string
	n := func(k string) int { return v[k].(int) }
	for _, p := range perApp {
		if n(p[0]) > n(p[1]) {
			errs = append(errs, fmt.Sprintf("%s: can't exceed %s (its ceiling, %d %s)", p[0], p[1], n(p[1]), byKey[p[1]].Unit))
		}
	}
	for _, p := range []struct {
		low, high, note string
		on              bool
	}{
		{"volume_max_gi", "override_volume_max_gi", " (the admin volume ceiling)", true},
		{"default_app_limit", "max_apps_per_user", "", true},
		{"admin_default_app_limit", "max_apps_per_admin", "", true},
		{"backup_max_bytes_per_app", "backup_max_bytes_total", "", true},
		// Clamped to the total wherever it is used, so only a change to it is checked against the total.
		{"backup_override_max_bytes_per_app", "backup_max_bytes_total", "", overrideChanged},
		{"backup_max_bytes_per_app", "backup_override_max_bytes_per_app", " (its ceiling)", true},
	} {
		if p.on && n(p.low) > n(p.high) {
			errs = append(errs, p.low+": can't exceed "+p.high+p.note)
		}
	}
	return errs
}

func text(v any) string {
	switch x := v.(type) {
	case bool:
		if x {
			return "1"
		}
		return "0"
	case int:
		return strconv.Itoa(x)
	}
	return v.(string)
}

// Update applies a partial change; a nil value resets a setting to its default. It returns what is wrong, in which case
// nothing was saved.
func (s *Settings) Update(ctx context.Context, changes pyjson.Obj, actor string) ([]string, error) {
	var errs []string
	for _, kv := range changes {
		if m := byKey[kv.K]; m == nil {
			errs = append(errs, kv.K+": unknown setting")
		} else if kv.V != nil {
			if msg := m.check(kv.V, s.most(m)); msg != "" {
				errs = append(errs, kv.K+": "+msg)
			}
		}
	}
	if errs != nil {
		return errs, nil
	}
	next := map[string]any{}
	for _, m := range registry {
		next[m.Key] = s.Get(ctx, m.Key)
	}
	ceiling := next["max_apps_per_user"].(int)
	overrideChanged := false
	write := map[string]any{}
	for _, kv := range changes {
		v := kv.V
		if n, ok := v.(int64); ok {
			v = int(n)
		}
		write[kv.K] = v
		if v == nil {
			v = s.defaults[kv.K]
		} else if kv.K == "backup_override_max_bytes_per_app" {
			overrideChanged = true
		}
		next[kv.K] = v
	}
	// Raising the user ceiling lifts the admin pair to at least that: admins never get fewer apps than users.
	if raised := next["max_apps_per_user"].(int); raised > ceiling {
		for _, k := range []string{"max_apps_per_admin", "admin_default_app_limit"} {
			if next[k].(int) < raised {
				next[k], write[k] = raised, raised
			}
		}
	}
	if errs = invariants(next, overrideChanged); errs != nil {
		return errs, nil
	}
	rows := map[string]*string{}
	for k, v := range write {
		if rows[k] = nil; v != nil {
			t := text(v)
			rows[k] = &t
		}
	}
	return nil, s.Save(ctx, rows, actor)
}

// Save writes rows as given (nil deletes one) and drops the cache.
func (s *Settings) Save(ctx context.Context, rows map[string]*string, actor string) error {
	now := store.Now()
	err := s.db.Tx(ctx, func(tx *store.Tx) error {
		for k, v := range rows {
			if _, err := tx.ExecContext(ctx, "DELETE FROM platform_settings WHERE `key` = ?", k); err != nil {
				return err
			}
			if v == nil {
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO platform_settings (`key`, value, updated_at, updated_by) VALUES (?, ?, ?, ?)", k, *v, now, actor); err != nil {
				return err
			}
		}
		return nil
	})
	s.mu.Lock()
	s.rows = nil
	s.mu.Unlock()
	return err
}

// Describe is the settings page: groups of settings with their values and bounds.
func (s *Settings) Describe(ctx context.Context, appDomain string) ([]pyjson.Obj, error) {
	type stamp struct {
		at store.Time
		by sql.NullString
	}
	rows, err := s.db.QueryContext(ctx, "SELECT `key`, updated_at, updated_by FROM platform_settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	saved := map[string]stamp{}
	for rows.Next() {
		var k string
		var t stamp
		if err := rows.Scan(&k, &t.at, &t.by); err != nil {
			return nil, err
		}
		saved[k] = t
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // before the next query: SQLite has one connection

	str := func(p *string) any {
		if p == nil {
			return nil
		}
		return *p
	}
	num := func(p *int) any {
		if p == nil {
			return nil
		}
		return *p
	}
	var order []string
	groups := map[string][]pyjson.Obj{}
	for _, m := range registry {
		t, overridden := saved[m.Key]
		placeholder := ""
		if m.Key == "abuse_contact_email" {
			placeholder = "abuse@" + appDomain
		}
		var by any
		if t.by.Valid {
			by = t.by.String
		}
		if groups[m.Group] == nil {
			order = append(order, m.Group)
		}
		groups[m.Group] = append(groups[m.Group], pyjson.Obj{{K: "key", V: m.Key}, {K: "label", V: m.Label}, {K: "description", V: m.Description},
			{K: "type", V: m.Type}, {K: "unit", V: m.Unit}, {K: "value", V: s.Get(ctx, m.Key)}, {K: "default", V: s.defaults[m.Key]},
			{K: "placeholder", V: placeholder}, {K: "overridden", V: overridden}, {K: "min", V: num(m.Min)}, {K: "max", V: num(s.most(&m))},
			{K: "ceiling_key", V: str(m.CeilingKey)}, {K: "default_key", V: str(m.DefaultKey)}, {K: "row", V: m.Row}, {K: "row_label", V: m.RowLabel},
			{K: "column", V: m.Column}, {K: "updated_at", V: t.at.JSON()}, {K: "updated_by", V: by}})
	}
	out := make([]pyjson.Obj, len(order))
	for i, g := range order {
		out[i] = pyjson.Obj{{K: "name", V: g}, {K: "settings", V: groups[g]}}
	}
	return out, nil
}
