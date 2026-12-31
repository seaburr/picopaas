package kaisen

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/spec"
	"github.com/seaburr/picopaas/server/internal/store"
)

type goldenDeploy struct{ Wanted, Hub, Costs [][]json.RawMessage }

func readDeploy(t testing.TB) (g goldenDeploy) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/kaisen_deploy.json")
	if err != nil {
		t.Fatal(err)
	}
	load(t, raw, &g)
	return g
}

func devConfig(t testing.TB, volumes string) *config.Config {
	t.Helper()
	cfg, err := config.Load(func(k string) string { return map[string]string{"ENVIRONMENT": "dev", "VOLUMES_ENABLED": volumes}[k] })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestWantLikePython(t *testing.T) {
	with := map[bool]*config.Config{true: devConfig(t, "1"), false: devConfig(t, "0")}
	for _, row := range readDeploy(t).Wanted {
		var text string
		var volumes bool
		var want any
		load(t, row[0], &text)
		load(t, row[1], &volumes)
		load(t, row[2], &want)
		w, err := Want(map[string]string{manifestPath: text}, with[volumes])
		var got any
		var no *DeployError
		if errors.As(err, &no) {
			got = map[string]any{"error": no.Text, "final": no.Final, "status": no.Status}
		} else {
			jobs := [][]any{}
			for _, j := range w.Jobs {
				jobs = append(jobs, []any{j.Name, j.Schedule, j.Command})
			}
			got = []any{w.Database, w.Bucket, w.Volume, jobs}
		}
		b, _ := json.Marshal(got)
		var same any
		load(t, b, &same)
		if !reflect.DeepEqual(same, want) {
			t.Errorf("%.200s\n got %.400s\nwant %.400s", text, b, row[2])
		}
	}
}

func TestExplainLikePython(t *testing.T) {
	for _, row := range readDeploy(t).Hub {
		var status int
		var left *string
		var body, text, code string
		for i, into := range []any{&status, &left, &body, &text, &code} {
			load(t, row[i], into)
		}
		if left == nil {
			left = new(string)
		}
		var got *GitHubError
		if !errors.As(explain(status, []byte(body), *left), &got) || got.Text != text || got.Code != code || got.Status != status {
			t.Errorf("%d %.80s\n got %s %s\nwant %s %s", status, body, got.Code, got.Text, code, text)
		}
	}
}

func TestCostLikePython(t *testing.T) {
	rows := readDeploy(t).Costs
	const each = 5 // cases for a model
	if len(rows) != each*len(prices) {
		t.Errorf("%d models have a price, not %d", len(prices), len(rows)/each)
	}
	for _, row := range rows {
		var model string
		var n [5]int64
		var usd float64
		load(t, row[0], &model)
		for i := range n {
			load(t, row[i+1], &n[i])
		}
		load(t, row[6], &usd)
		if got := Cost(model, Usage{In: n[0], Out: n[1], CacheWrite: n[2], CacheRead: n[3], Searches: n[4]}); math.Abs(got-usd) > 1e-12 {
			t.Errorf("%s %v: %v, not %v", model, n, got, usd)
		}
	}
}

// FuzzWant: a model writes kaisen.json, and what it asks for ends up in a spec and in the cluster.
func FuzzWant(f *testing.F) {
	for i, row := range readDeploy(f).Wanted {
		if i%9 == 0 {
			var text string
			load(f, row[0], &text)
			f.Add(text)
		}
	}
	cfg := devConfig(f, "1")
	f.Fuzz(func(t *testing.T, text string) {
		w, err := Want(map[string]string{manifestPath: text}, cfg)
		if err != nil {
			var no *DeployError
			if !errors.As(err, &no) || no.Text == "" || no.Status == 0 {
				t.Errorf("%v", err)
			}
			return
		}
		if len(w.Jobs) > cfg.JobsMax || w.Database != "" && w.engine() == "" {
			t.Errorf("%+v", w)
		}
		if w.Volume != "" {
			if at, err := spec.MountPath(w.Volume); err != nil || at != w.Volume {
				t.Errorf("%q: %q %v", w.Volume, at, err)
			}
		}
		for _, j := range w.Jobs {
			if !spec.JobName(j.Name) || spec.Command(j.Command) != nil {
				t.Errorf("%+v", j)
			}
		}
	})
}

// FuzzPreviewSpec: whatever a name or a value is, the spec says exactly that and nothing else.
func FuzzPreviewSpec(f *testing.F) {
	f.Add("Tea", "red")
	f.Add("Tea \U0001f375 & \"cake\"", "a\nsecrets:\n  - X")
	f.Add("a: b # c", "\\\" ' \u2028 \x00 \x7f \ufeff ${{ db.url }} &a *a !!int 5")
	box, err := fernet.New(base64.URLEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, name, value string) {
		if !utf8.ValidString(name) || !utf8.ValidString(value) || strings.TrimSpace(name) == "" {
			t.Skip()
		}
		token, err := box.Encrypt(value)
		if err != nil {
			t.Fatal(err)
		}
		p := &Preview{App: &store.App{}, Env: []store.EnvVar{{Key: "COLOR", Token: token}}, Build: &Build{}, Want: &Wanted{}}
		text, secrets := p.Spec(name, "reg.example.com/x:1", "team", "https://x.example.com/b", "abc", box)
		sp, err := spec.Parse(text, 5)
		if err != nil {
			if strings.Contains(err.Error(), "YAML") {
				t.Errorf("%q %q: %v", name, value, err)
			}
			return // such as a name that's too long
		}
		if sp.Port != previewPort || sp.DB || sp.Storage || len(sp.Secrets) != 1 || sp.Secrets[0] != bundleVar || len(secrets) != 1 {
			t.Errorf("%q %q changed the spec: %+v", name, value, sp)
		}
		for _, kv := range sp.Env {
			if kv.Key == "COLOR" && kv.Value != value {
				t.Errorf("%q became %q", value, kv.Value)
			}
		}
	})
}
