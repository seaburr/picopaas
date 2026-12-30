package manifests

import (
	"database/sql"
	"encoding/json"
	"os"
	"testing"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/resources"
)

type endpoint struct {
	IPs  []string
	Port int64
}

func (e *endpoint) of() *Endpoint {
	if e == nil {
		return nil
	}
	return &Endpoint{e.IPs, e.Port}
}

type goldenApp struct {
	ID                   int64
	Hostname             string
	Label, Custom, Nonce string
	Image                string
	ImageRef             string `json:"image_ref"`
	Port, Replicas       int64
	Limits, Used         map[string]int64
	RunAs                *int64 `json:"run_as"`
	Sensitive, Suspended bool
	Job                  bool
	Storage, Backup      *endpoint
	Env                  map[string]string
	Health               *struct {
		Path    string
		Timeout int64
	}
	Volume *struct {
		Size  int64
		Mount string
	}
	DB *struct {
		Engine, CA string
		Port       int64
	}
}

func (g *goldenApp) app() *App {
	l, u := g.Limits, g.Used
	a := &App{ID: g.ID, Hostname: g.Hostname, PlatformLabel: g.Label, CustomHost: g.Custom, Image: g.Image, ImageRef: g.ImageRef, Port: g.Port, Env: g.Env,
		Replicas: g.Replicas, RestartNonce: g.Nonce, SensitivePaths: g.Sensitive, Suspended: g.Suspended, JobPod: g.Job, Storage: g.Storage.of(), Backup: g.Backup.of(),
		Limits: resources.Limits{CPULimitM: l["cpu_limit_m"], CPURequestM: l["cpu_request_m"], MemLimitMi: l["mem_limit_mi"], MemRequestMi: l["mem_request_mi"],
			EphemeralMi: l["ephemeral_limit_mi"], EgressMbit: l["egress_mbit"]},
		Used: Used{u["cpu_limit_m"], u["mem_limit_mi"], u["ephemeral_limit_mi"], u["pods"]}}
	if g.RunAs != nil {
		a.RunAs = sql.NullInt64{Int64: *g.RunAs, Valid: true}
	}
	if g.Health != nil {
		a.Health = &Health{g.Health.Path, g.Health.Timeout}
	}
	if g.Volume != nil {
		a.Volume = &Volume{g.Volume.Size, g.Volume.Mount}
	}
	if g.DB != nil {
		a.Engine, a.DBPort, a.DBCA = g.DB.Engine, g.DB.Port, g.DB.CA
	}
	return a
}

// Every app Python rendered gives the same hash here: nothing restarts when the servers are switched.
func TestSameAsPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/manifests.json")
	if err != nil {
		t.Fatal(err)
	}
	var clusters []struct {
		Env   map[string]string
		Cases []struct {
			App        goldenApp
			Hash, Jobs string
			Doc        []json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &clusters); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, cl := range clusters {
		c, err := config.Load(func(k string) string { return cl.Env[k] })
		if err != nil {
			t.Fatal(err)
		}
		for i, g := range cl.Cases {
			a := g.App.app()
			objects := Render(c, a)
			cron := CronJob{ID: 3, Name: "Nightly \u00e9", Schedule: "5 4 * * *", Command: []string{"sh", "-c", "echo <1>"}, Suspended: a.Suspended}
			jobs := []any{cron.Render(&c.Cluster, a), RunJob(&c.Cluster, a, 4, cron.Command, 1200)}
			for k, want := range map[int]string{0: g.Hash, 1: g.Jobs} {
				got := [][]any{objects, jobs}[k]
				h, err := Hash(c.SecretKey, got)
				if err != nil {
					t.Fatal(err)
				}
				if n++; h == want {
					continue
				}
				t.Errorf("cluster %v, case %d, part %d: another hash than Python's", cl.Env, i, k)
				if g.Doc != nil {
					theirs, _ := pyjson.Unmarshal(g.Doc[k])
					for j, o := range theirs.([]any) {
						w, _ := pyjson.Marshal(o, pyjson.Sorted)
						var m []byte
						if j < len(got) {
							m, _ = pyjson.Marshal(got[j], pyjson.Sorted)
						}
						if string(m) != string(w) {
							t.Fatalf("object %d\n go     %s\n python %s", j, m, w)
						}
					}
				}
			}
		}
	}
	if n < 1000 {
		t.Errorf("compared only %d renders", n)
	}
}
