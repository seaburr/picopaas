package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

func n(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }

func rules(t *testing.T) *Rules {
	t.Helper()
	url := storetest.New(t)
	c, err := config.Load(func(k string) string { return map[string]string{"DATABASE_URL": url}[k] })
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Rules{Config: c, Settings: settings.New(db, c)}
}

func TestEffective(t *testing.T) {
	r, ctx := rules(t), context.Background()
	def := r.Effective(ctx, &store.App{})
	if def != r.Ceilings(ctx, &store.App{}) || def.CPULimitM == 0 || def.MemLimitMi == 0 || def.DBConnections == 0 {
		t.Fatalf("defaults: %+v", def)
	}
	if pg := r.Effective(ctx, &store.App{Engine: "pg"}); pg.DBConnections != int64(r.Config.PGConnections) {
		t.Errorf("a PostgreSQL app gets %d connections", pg.DBConnections)
	}
	for name, tt := range map[string]struct {
		app  store.App
		want func(*Limits)
	}{
		"the owner lowers":                 {store.App{OwnerCPUM: n(100), OwnerMemMi: n(200)}, func(l *Limits) { l.CPULimitM, l.MemLimitMi = 100, 200 }},
		"the owner can't raise":            {store.App{OwnerCPUM: n(90000), OwnerStorageMB: n(90000)}, func(*Limits) {}},
		"an admin raises":                  {store.App{CPULimitM: n(900), EgressMbit: n(50)}, func(l *Limits) { l.CPULimitM, l.EgressMbit = 900, 50 }},
		"an admin lowers below the owner":  {store.App{CPULimitM: n(80), OwnerCPUM: n(100)}, func(l *Limits) { l.CPULimitM, l.CPURequestM = 80, min(80, l.CPURequestM) }},
		"requests never exceed the limits": {store.App{OwnerMemMi: n(64), MemRequestMi: n(300)}, func(l *Limits) { l.MemLimitMi, l.MemRequestMi = 64, 64 }},
		"a volume lifts a choice too low": {store.App{VolumeGi: n(1), OwnerMemMi: n(64)}, func(l *Limits) {
			l.MemLimitMi = config.OwnerVolumeMemMinMi
			l.MemRequestMi = min(l.MemRequestMi, l.MemLimitMi)
		}},
		"zero is the same as nothing there": {store.App{CPULimitM: n(0), OwnerCPUM: n(0)}, func(*Limits) {}},
	} {
		want := def
		tt.want(&want)
		if got := r.Effective(ctx, &tt.app); got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}

func TestDescribe(t *testing.T) {
	r, ctx := rules(t), context.Background()
	out, exceeds := r.Describe(ctx, &store.App{CPULimitM: n(900), OwnerCPUM: n(100)})
	raw, err := json.Marshal(map[string]any{"cpu": must(out.Get("cpu_limit_m")), "overridden": must(out.Get("overridden"))})
	if err != nil || !exceeds || string(raw) != `{"cpu":100,"overridden":true}` {
		t.Errorf("%s, exceeds %v, %v", raw, exceeds, err)
	}
	if out, exceeds := r.Describe(ctx, &store.App{OwnerCPUM: n(100)}); exceeds || must(out.Get("overridden")) != false {
		t.Error("an owner's own choice counts as an administrator's")
	}
}

func must(v any, _ bool) any { return v }

func TestOverrides(t *testing.T) {
	if got := OverrideText(&store.App{CPULimitM: n(300)}); got != "cpu_request_m=None,cpu_limit_m=300,mem_request_mi=None,mem_limit_mi=None,ephemeral_limit_mi=None,egress_mbit=None,"+
		"db_max_connections=None,db_quota_mb=None,storage_quota_mb=None,image_size_mb=None" {
		t.Error(got)
	}
	set := settings.New(nil, &config.Config{NodeCPUM: 1500, NodeMemMi: 2560})
	if big := settings.New(nil, &config.Config{NodeCPUM: 3500, NodeMemMi: 6000}); big.Max("cpu_limit_max_m") != 3500 || big.Max("mem_limit_max_mi") != 6000 || big.Max("max_replicas") != set.Max("max_replicas") {
		t.Error("the size of a node doesn't count")
	}
	for _, o := range Overrides {
		var a store.App
		*o.Of(&a) = n(5)
		if o.Max(set) <= o.Min || a == (store.App{}) {
			t.Errorf("%s: %d to %d", o.Key, o.Min, o.Max(set))
		}
	}
	if Nullable(sql.NullInt64{}) != nil || Nullable(n(3)) != int64(3) {
		t.Error("Nullable")
	}
}
