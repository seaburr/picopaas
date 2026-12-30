package spec

import (
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func golden(t testing.TB, name string, v any) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/" + name)
	if err == nil {
		err = json.Unmarshal(raw, v)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func text(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

type case_ struct {
	In          string
	DB, Storage bool
	Out         string
	Error       string
}

func TestRulesMatchPython(t *testing.T) {
	var want struct {
		Keys, Values, Health, Mounts []case_
	}
	golden(t, "rules.json", &want)
	for _, c := range want.Keys {
		if got := text(EnvKey(c.In)); got != c.Error {
			t.Errorf("key %q:\n got  %s\n want %s", c.In, got, c.Error)
		}
	}
	for _, c := range want.Values {
		if got := text(EnvValue(c.In, c.DB, c.Storage)); got != c.Error {
			t.Errorf("value %q (%v, %v):\n got  %s\n want %s", c.In, c.DB, c.Storage, got, c.Error)
		}
	}
	for _, c := range want.Health {
		if got := text(CheckHealthPath(c.In)); got != c.Error {
			t.Errorf("health %q:\n got  %s\n want %s", c.In, got, c.Error)
		}
	}
	for _, c := range want.Mounts {
		if out, err := MountPath(c.In); out != c.Out || text(err) != c.Error {
			t.Errorf("mount %q:\n got  %q %v\n want %q %s", c.In, out, err, c.Out, c.Error)
		}
	}
	if EnvSize(strings.Repeat("x", 8192)) != nil || !strings.HasPrefix(text(EnvSize(strings.Repeat("é", 4097))), "This value is 8194 bytes; an env var value can be at most 8 KiB.") {
		t.Error("the size limit of a value")
	}
}

type specCase struct {
	In    string
	Known string // what the Go server does where it differs: "refused" in other words, or "accepted"
	Error string
	Out   *struct {
		Name, Image    string
		Port           int64
		Project        string
		AllowSensitive bool `json:"allowSensitivePaths"`
		Resources      struct {
			DB, Storage bool
			Engine      string `json:"db_engine"`
			Volume      *struct {
				SizeGi    int64
				MountPath string
			}
		}
		Health struct {
			Enabled bool
			Path    string
			Timeout *int64 `json:"timeoutSeconds"`
		} `json:"healthCheck"`
		Env     [][2]string
		Secrets []string
		Owner   map[string]*int64
	}
}

func null(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

func (c *specCase) want() *Spec {
	o := c.Out
	s := &Spec{Name: o.Name, Image: o.Image, Engine: o.Resources.Engine, Port: o.Port, DB: o.Resources.DB, Storage: o.Resources.Storage, Owner: map[string]sql.NullInt64{},
		Health: o.Health.Enabled, HealthPath: o.Health.Path, HealthTimeout: null(o.Health.Timeout), SensitivePaths: o.AllowSensitive, Project: o.Project}
	if v := o.Resources.Volume; v != nil {
		s.Volume = &Volume{v.SizeGi, v.MountPath}
	}
	for py, api := range map[string]string{"cpuM": "cpu_limit_m", "memoryMi": "mem_limit_mi", "scratchMi": "ephemeral_limit_mi", "storageMb": "storage_quota_mb"} {
		if v, ok := o.Owner[py]; ok {
			s.Owner[api] = null(v)
		}
	}
	for _, kv := range o.Env {
		s.Env = append(s.Env, Env{kv[0], kv[1]})
	}
	if len(o.Secrets) > 0 {
		s.Secrets = o.Secrets
	}
	return s
}

func TestParseMatchesPython(t *testing.T) {
	var cases []specCase
	golden(t, "specs.json", &cases)
	if len(cases) < 150 {
		t.Fatal(len(cases))
	}
	for _, c := range cases {
		got, err := Parse(c.In, 1000)
		switch {
		case c.Known != "":
			accepted := err == nil || strings.HasSuffix(err.Error(), "a: isn't a known field") // the YAML was fine
			if accepted != (c.Known == "accepted") {
				t.Errorf("%.80q: %v, want it %s", c.In, err, c.Known)
			}
		case c.Out == nil && text(err) != c.Error:
			t.Errorf("%.80q:\n got  %v\n want %s", c.In, err, c.Error)
		case c.Out != nil && (err != nil || !reflect.DeepEqual(got, c.want())):
			t.Errorf("%.80q:\n got  %+v %v\n want %+v", c.In, got, err, c.want())
		}
	}
}

// FuzzParse: whatever the text, there is an answer, and what is accepted keeps to the rules.
func FuzzParse(f *testing.F) {
	var cases []specCase
	golden(f, "specs.json", &cases)
	for _, c := range cases {
		if len(c.In) < 2000 {
			f.Add(c.In)
		}
	}
	f.Fuzz(func(t *testing.T, doc string) {
		s, err := Parse(doc, 10)
		if err != nil {
			if _, ours := err.(Error); !ours || err.Error() == "" {
				t.Fatalf("%q: %v", doc, err)
			}
			return
		}
		mount, _ := MountPath("/data")
		if s.Volume != nil {
			mount, err = MountPath(s.Volume.Mount)
		}
		if s.Name == "" || s.Image == "" || s.Port < PortMin || s.Port > PortMax || err != nil || mount == "" || CheckHealthPath(s.HealthPath) != nil || s.Volume != nil && (s.Volume.SizeGi < 1 || s.Volume.SizeGi > 10) {
			t.Fatalf("%q: %+v", doc, s)
		}
	})
}

func FuzzEnvValue(f *testing.F) {
	for _, v := range []string{"${{ db.url }}", "${{", "x${{app.host}}${{ storage.bucket }}", "${{ ${{ db.url }} }}"} {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if EnvValue(v, false, false) == nil && strings.Contains(strings.NewReplacer("${{ app.url }}", "", "${{ app.host }}", "").Replace(v), "db.") && strings.Contains(v, "${{db.") {
			t.Fatalf("%q names a database the app doesn't have", v)
		}
	})
}
