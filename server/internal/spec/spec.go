package spec

import (
	"database/sql"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/config"
)

// MaxBytes is the size limit of a spec.
const MaxBytes = 64 * 1024

// Env is one env var as its owner wrote it.
type Env struct{ Key, Value string }

// Volume is a request for persistent storage.
type Volume struct {
	SizeGi int64
	Mount  string
}

// Spec is an app described in YAML.
type Spec struct {
	Name, Image, Engine string
	Port                int64
	DB, Storage         bool
	Volume              *Volume
	Owner               map[string]sql.NullInt64 // the owner's limits by their API names; absent = unchanged, null = the most possible
	Health              bool
	HealthPath          string
	HealthTimeout       sql.NullInt64
	SensitivePaths      bool
	Env                 []Env
	Secrets             []string
	Project             string // a slug; "" = none given
}

// reader collects what is wrong with one mapping, in the order of the fields.
type reader struct {
	in   mapping
	path string // "resources, "
	read map[string]bool
	errs *[]string
}

func (r *reader) fail(field, msg string) { *r.errs = append(*r.errs, r.path+field+": "+msg) }

func (r *reader) take(field string, required bool) (any, bool) {
	r.read[field] = true
	i := r.in.index(entry{key: field, text: true})
	if i < 0 {
		if required {
			r.fail(field, "is required")
		}
		return nil, false
	}
	return r.in[i].value, true
}

const wrongType = "has the wrong type"

// field reads one that has a default.
func field[T any](r *reader, name string, def T) T {
	v, ok := r.take(name, false)
	if !ok {
		return def
	}
	t, ok := v.(T)
	if !ok {
		r.fail(name, wrongType)
		return def
	}
	return t
}

func (r *reader) text(name string, required bool, longest int) string {
	v, ok := r.take(name, required)
	if !ok || v == nil && !required {
		return ""
	}
	s, ok := v.(string)
	switch n := utf8.RuneCountInString(s); {
	case !ok:
		r.fail(name, wrongType)
	case n == 0:
		r.fail(name, "can't be empty")
	case n > longest:
		r.fail(name, "is too long")
	}
	return s
}

func (r *reader) number(name string, v any, lo, hi int64, outside string) int64 {
	n, ok := v.(*big.Int)
	if !ok {
		r.fail(name, wrongType)
		return 0
	}
	if n.Cmp(big.NewInt(lo)) < 0 || n.Cmp(big.NewInt(hi)) > 0 {
		r.fail(name, outside)
		return 0
	}
	return n.Int64()
}

const outOfRange = "is out of range"

func (r *reader) oneOf(name string, required bool, values ...string) string {
	v, ok := r.take(name, required)
	if !ok {
		return values[0]
	}
	s, _ := v.(string)
	if !slices.Contains(values, s) {
		r.fail(name, "must be '"+strings.Join(values, "' or '")+"'")
	}
	return s
}

// section reads a nested mapping with fn. An absent one is read as an empty one.
func (r *reader) section(name string, fn func(*reader)) {
	in := field(r, name, mapping{})
	sub := &reader{in: in, path: r.path + name + ", ", read: map[string]bool{}, errs: r.errs}
	fn(sub)
	sub.done()
}

// done reports the fields that nothing has read.
func (r *reader) done() {
	for _, e := range r.in {
		switch {
		case !e.text:
			r.fail(e.key, "Keys should be strings")
		case !r.read[e.key]:
			r.fail(e.key, "isn't a known field")
		}
	}
}

// clamp makes a 64-bit number of any whole one.
func clamp(n *big.Int) int64 {
	switch {
	case n.IsInt64():
		return n.Int64()
	case n.Sign() < 0:
		return math.MinInt64
	}
	return math.MaxInt64
}

// Parse reads a spec. maxVolumeGi is the most the platform could ever allow; an Error says what is wrong.
func Parse(text string, maxVolumeGi int64) (*Spec, error) {
	if len(text) > MaxBytes {
		return nil, Error(fmt.Sprintf("Spec is over the %d KB limit. Remove comments or unused entries.", MaxBytes/1024))
	}
	doc, err := read(text)
	if err != nil {
		return nil, err
	}
	in, ok := doc.(mapping)
	if !ok {
		return nil, Error("A spec must be a YAML mapping of keys and values, starting with apiVersion: picopaas/v1.")
	}
	var errs []string
	r, s := &reader{in: in, read: map[string]bool{}, errs: &errs}, &Spec{Owner: map[string]sql.NullInt64{}}
	r.oneOf("apiVersion", true, "picopaas/v1")
	s.Name, s.Image = r.text("name", true, 255), r.text("image", true, 512)
	if v, ok := r.take("port", true); ok {
		s.Port = r.number("port", v, PortMin, PortMax, "must be 1024-65535 (non-root containers can't bind privileged ports)")
	}
	r.section("resources", s.resources(maxVolumeGi))
	r.section("healthCheck", s.health)
	s.SensitivePaths = field(r, "allowSensitivePaths", false)
	for _, e := range field(r, "env", mapping{}) {
		v, ok := e.value.(string)
		if !e.text {
			r.fail("env, "+e.key+", [key]", wrongType)
		}
		if !ok {
			r.fail("env, "+e.key, wrongType)
		}
		s.Env = append(s.Env, Env{e.key, v})
	}
	for i, v := range field(r, "secrets", []any{}) {
		name, ok := v.(string)
		if !ok {
			r.fail(fmt.Sprintf("secrets, item %d", i+1), wrongType)
		}
		s.Secrets = append(s.Secrets, name)
	}
	s.Project = r.text("project", false, 80)
	r.done()
	if len(errs) > 0 {
		return nil, Error(strings.Join(errs, "; "))
	}
	return s, s.names()
}

// names checks that no name is there twice.
func (s *Spec) names() error {
	secret := map[string]bool{}
	for _, name := range s.Secrets {
		if secret[name] {
			return Error("secrets: each name can only be listed once.")
		}
		secret[name] = true
	}
	var both []string
	for _, e := range s.Env {
		if secret[e.Key] {
			both = append(both, e.Key)
		}
	}
	if len(both) > 0 {
		slices.Sort(both)
		return Error(strings.Join(both, ", ") + " appears under both env and secrets. Keep it in one place.")
	}
	return nil
}

func (s *Spec) resources(maxVolumeGi int64) func(*reader) {
	return func(r *reader) {
		s.DB = field(r, "db", false)
		s.Engine = r.oneOf("db_engine", false, "mysql", "pg")
		s.Storage = field(r, "storage", false)
		if v, ok := r.take("volume", false); ok && v != nil {
			r.section("volume", func(r *reader) {
				s.Volume = &Volume{config.VolumeDefaultGi, config.VolumeDefaultMount}
				if v, ok := r.take("sizeGi", false); ok {
					s.Volume.SizeGi = r.number("sizeGi", v, 1, maxVolumeGi, outOfRange)
				}
				mount := field(r, "mountPath", config.VolumeDefaultMount)
				if utf8.RuneCountInString(mount) > MountPathMax {
					r.fail("mountPath", "is too long")
				} else if clean, err := MountPath(mount); err != nil {
					r.fail("mountPath", err.Error())
				} else {
					s.Volume.Mount = clean
				}
			})
		}
		for _, f := range [][2]string{{"cpuM", "cpu_limit_m"}, {"memoryMi", "mem_limit_mi"}, {"scratchMi", "ephemeral_limit_mi"}, {"storageMb", "storage_quota_mb"}} {
			v, ok := r.take(f[0], false)
			n, isInt := v.(*big.Int)
			switch {
			case isInt:
				s.Owner[f[1]] = sql.NullInt64{Int64: clamp(n), Valid: true}
			case ok && v == nil:
				s.Owner[f[1]] = sql.NullInt64{}
			case ok:
				r.fail(f[0], wrongType)
			}
		}
	}
}

func (s *Spec) health(r *reader) {
	s.Health = field(r, "enabled", false)
	s.HealthPath = field(r, "path", HealthPath)
	if err := CheckHealthPath(s.HealthPath); err != nil {
		r.fail("path", err.Error())
	}
	if v, ok := r.take("timeoutSeconds", false); ok && v != nil {
		s.HealthTimeout = sql.NullInt64{Int64: r.number("timeoutSeconds", v, HealthTimeoutMin, HealthTimeoutMax, outOfRange), Valid: true}
	}
}
