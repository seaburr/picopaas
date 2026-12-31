package advisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/settings"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

type golden struct {
	Now    string
	Tables [][2]json.RawMessage // name and rows
	Want   [][2]json.RawMessage // of each app, for its owner and for an administrator
}

func read(t *testing.T) (g golden, now time.Time) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/advice.json")
	if err == nil {
		err = json.Unmarshal(raw, &g)
	}
	if err == nil {
		now, err = time.Parse("2006-01-02T15:04:05", g.Now)
	}
	if err != nil {
		t.Fatal(err)
	}
	return g, now
}

func (g *golden) fill(t *testing.T, db *store.DB) {
	t.Helper()
	tx, err := db.RawForTests().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range g.Tables {
		var name string
		var rows []pyjson.Obj
		if err := json.Unmarshal(x[0], &name); err != nil {
			t.Fatal(err)
		}
		all, err := pyjson.Unmarshal(x[1])
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range all.([]any) {
			rows = append(rows, row.(pyjson.Obj))
		}
		for _, row := range rows {
			names, marks, args := make([]string, len(row)), make([]string, len(row)), make([]any, len(row))
			for i, kv := range row {
				names[i], marks[i], args[i] = kv.K, "?", kv.V
			}
			if _, err := tx.ExecContext(t.Context(), fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", name, strings.Join(names, ", "), strings.Join(marks, ", ")), args...); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func rulesFor(t *testing.T, db *store.DB, url string) *resources.Rules {
	t.Helper()
	cfg, err := config.Load(func(k string) string {
		return map[string]string{"ENVIRONMENT": "dev", "DATABASE_URL": url, "VOLUMES_ENABLED": "1"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	return &resources.Rules{Config: cfg, Settings: settings.New(db, cfg)}
}

// TestLikePython has every rule look at the same apps as Python's, and compares every word.
func TestLikePython(t *testing.T) {
	storetest.SQLiteOnly(t)
	url := storetest.New(t)
	left := 1 << 30
	db := storetest.Faulty(strings.TrimPrefix(url, "sqlite:///"), &left)
	defer db.Close()
	g, now := read(t)
	g.fill(t, db)
	limits := rulesFor(t, db, url)
	apps, err := store.Apps(t.Context(), db, "TRUE ORDER BY id")
	if err != nil || len(apps) != len(g.Want) {
		t.Fatal(len(apps), err)
	}
	all, err := Load(t.Context(), db, limits, apps, now)
	if err != nil {
		t.Fatal(err)
	}
	wrong := 0
	for i, f := range all {
		for j, admin := range []bool{false, true} {
			found := []any{}
			for _, x := range f.Findings(admin) {
				found = append(found, x.JSON())
			}
			got, err := pyjson.Marshal(found, pyjson.Options{Compact: true, ASCII: true})
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(g.Want[i][j]) {
				if wrong++; wrong < 5 {
					t.Errorf("app %d, administrator %v:\n go     %s\n python %s", apps[i].ID, admin, got, g.Want[i][j])
				}
			}
		}
	}
	if wrong > 0 {
		t.Errorf("%d answers differ", wrong)
	}
	failed := 0
	for n := 1; ; n++ { // a database that stops answering at each statement in turn
		left = n
		_, err := Load(t.Context(), db, limits, apps[:1], now)
		if left > 0 {
			break
		}
		if errors.Is(err, storetest.ErrInjected) {
			failed++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if left = 1 << 30; failed < 6 { // the settings have defaults to fall back on
		t.Errorf("only %d failures are noticed", failed)
	}
}

func TestWithoutApps(t *testing.T) {
	storetest.SQLiteOnly(t)
	left := 1 << 30
	url := storetest.New(t)
	db := storetest.Faulty(strings.TrimPrefix(url, "sqlite:///"), &left)
	defer db.Close()
	if all, err := Load(t.Context(), db, rulesFor(t, db, url), nil, time.Now()); err != nil || len(all) != 0 {
		t.Error(all, err)
	}
}
