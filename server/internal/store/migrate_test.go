package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

func migrated(t *testing.T) *store.DB {
	db, err := store.Dial(&config.Config{DatabaseURL: storetest.New(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func rows(t *testing.T, db *store.DB, q string, args ...any) (out []string) {
	t.Helper()
	r, err := db.RawForTests().Query(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for r.Next() {
		var a, b string
		if err := r.Scan(&a, &b); err != nil {
			t.Fatal(err)
		}
		out = append(out, a+" "+strings.ToLower(b))
	}
	if r.Err() != nil {
		t.Fatal(r.Err())
	}
	return out
}

// Every kind of database gets the same tables, columns, limits and unique keys. After a migration that changes them, run
// this once with UPDATE_TABLES=1.
func TestTablesAreTheSameEverywhere(t *testing.T) {
	db := migrated(t)
	columns := "SELECT CONCAT(table_name, '.', column_name), CONCAT(CASE WHEN is_nullable = 'YES' THEN 'null' ELSE 'not null' END, CASE WHEN data_type IN ('varchar', 'character varying') THEN CONCAT(' ', character_maximum_length) ELSE '' END) FROM information_schema.columns WHERE table_schema = "
	keys, here := "", ""
	switch db.Dialect {
	case store.MySQL:
		here = "DATABASE()"
		keys = "SELECT table_name, GROUP_CONCAT(column_name ORDER BY seq_in_index SEPARATOR ',') FROM information_schema.statistics WHERE table_schema = DATABASE() AND non_unique = 0 GROUP BY table_name, index_name"
	case store.Postgres:
		here = "current_schema()"
		keys = "SELECT t.relname, string_agg(a.attname, ',' ORDER BY k.n) FROM pg_index i JOIN pg_class t ON t.oid = i.indrelid JOIN pg_namespace s ON s.oid = t.relnamespace, unnest(i.indkey) WITH ORDINALITY k(col, n) JOIN pg_attribute a ON a.attnum = k.col WHERE a.attrelid = i.indrelid AND i.indisunique AND s.nspname = current_schema() GROUP BY t.relname, i.indexrelid"
	default:
		columns = "SELECT t.name || '.' || c.name, CASE WHEN c.\"notnull\" THEN 'not null' ELSE 'null' END || CASE WHEN c.type LIKE 'VARCHAR(%' THEN ' ' || replace(substr(c.type, 9), ')', '') ELSE '' END FROM sqlite_master t, pragma_table_info(t.name) c WHERE t.type = 'table'"
		keys = "SELECT t.name, (SELECT group_concat(name, ',') FROM (SELECT name FROM pragma_index_info(i.name) ORDER BY seqno)) FROM sqlite_master t, pragma_index_list(t.name) i WHERE t.type = 'table' AND i.\"unique\" " +
			"UNION SELECT t.name, c.name FROM sqlite_master t, pragma_table_info(t.name) c WHERE t.type = 'table' AND c.pk = 1 AND c.type = 'INTEGER' AND (SELECT COUNT(*) FROM pragma_table_info(t.name) WHERE pk > 0) = 1"
	}
	if here != "" {
		columns += here
	}
	got := map[string][]string{"columns": rows(t, db, columns), "unique": rows(t, db, keys)}
	for k := range got {
		got[k] = slices.DeleteFunc(got[k], func(s string) bool { return strings.HasPrefix(s, "goose_") || strings.HasPrefix(s, "sqlite_") })
		slices.Sort(got[k])
	}
	const file = "../../testdata/tables.json"
	if os.Getenv("UPDATE_TABLES") != "" {
		raw, _ := json.MarshalIndent(got, "", " ")
		if err := os.WriteFile(file, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string][]string
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		for _, s := range want[k] {
			if !slices.Contains(got[k], s) {
				t.Errorf("%s: missing %s", k, s)
			}
		}
		for _, s := range got[k] {
			if !slices.Contains(want[k], s) {
				t.Errorf("%s: only here %s", k, s)
			}
		}
	}
}

// Several pods start at the same moment: one makes the tables, the others wait and find them.
func TestMigrateTogether(t *testing.T) {
	db := migrated(t)
	if ran, err := db.Migrate(t.Context()); err != nil || len(ran) != 0 {
		t.Error("again:", ran, err)
	}
	for _, s := range tables(t, db) {
		change(t, db, "DROP TABLE "+s)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var all []string
	for range 3 {
		wg.Go(func() {
			ran, err := db.Migrate(context.Background())
			mu.Lock()
			defer mu.Unlock()
			if all = append(all, ran...); err != nil {
				t.Error(err)
			}
		})
		if db.Dialect == store.SQLite { // serves one process
			wg.Wait()
		}
	}
	wg.Wait()
	if len(all) != len(files(t, db)) {
		t.Error(all)
	}
}

// The switch from Python: the tables and the rows stay, and the first migration counts as done.
func TestAdoptAlembic(t *testing.T) {
	db := migrated(t)
	change(t, db, "INSERT INTO users (id, email, password_hash, `role`, status, app_limit, created_at) VALUES (7, 'a@example.com', 'x', 'user', 'active', 5, '2026-01-01 00:00:00')")
	change(t, db, "DROP TABLE goose_db_version")
	change(t, db, "DROP TABLE app_registry_logins") // what came after Python
	change(t, db, "CREATE TABLE alembic_version (version_num VARCHAR(32) NOT NULL)")
	refused := func(why string) {
		t.Helper()
		if ran, err := db.Migrate(t.Context()); err == nil || len(ran) != 0 || !strings.Contains(err.Error(), "Alembic's revision") {
			t.Errorf("%s: %v %v", why, ran, err)
		}
	}
	refused("no revision")
	change(t, db, "INSERT INTO alembic_version VALUES ('0123456789ab')")
	refused("an old revision")
	change(t, db, "UPDATE alembic_version SET version_num = ?", heads(t))
	for _, want := range []int{len(files(t, db)) - 1, 0} {
		if ran, err := db.Migrate(t.Context()); err != nil || len(ran) != want {
			t.Error(ran, err)
		}
	}
	if u, err := db.UserByID(t.Context(), 7); err != nil || u == nil || u.Email != "a@example.com" {
		t.Error(u, err)
	}
}

// heads is the last revision of the Python server's migrations.
func heads(t *testing.T) string {
	t.Helper()
	dir, err := os.ReadDir("../../../alembic/versions")
	if err != nil {
		t.Skip("Alembic's files are gone; lastAlembic never changes again")
	}
	id := regexp.MustCompile(`(?m)^(down_)?revision\b[^=\n]*= *['"(]*(\w+)['"]?(?:, *['"](\w+))?`)
	all, below := map[string]bool{}, map[string]bool{}
	for _, f := range dir {
		if f.IsDir() {
			continue
		}
		raw, err := os.ReadFile("../../../alembic/versions/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range id.FindAllStringSubmatch(string(raw), -1) {
			if m[1] == "" {
				all[m[2]] = true
			} else {
				below[m[2]], below[m[3]] = true, true
			}
		}
	}
	var out []string
	for r := range all {
		if !below[r] {
			out = append(out, r)
		}
	}
	if len(out) != 1 {
		t.Fatal(out)
	}
	return out[0]
}

func files(t *testing.T, db *store.DB) []os.DirEntry {
	t.Helper()
	var out []os.DirEntry
	for i, kind := range []string{"mysql", "postgres", "sqlite"} {
		dir, err := os.ReadDir("migrations/" + kind)
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 && fmt.Sprint(names(dir)) != fmt.Sprint(names(out)) {
			t.Errorf("%s has other files: %v %v", kind, names(dir), names(out))
		}
		out = dir
	}
	return out
}

func names(dir []os.DirEntry) (out []string) {
	for _, f := range dir {
		out = append(out, f.Name())
	}
	return out
}

func tables(t *testing.T, db *store.DB) []string {
	t.Helper()
	q := "SELECT name, '' FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'"
	switch db.Dialect {
	case store.MySQL:
		db.RawForTests().SetMaxOpenConns(8)
		change(t, db, "SET GLOBAL foreign_key_checks = 0")
		db.RawForTests().SetMaxIdleConns(0) // a new connection takes the setting
		t.Cleanup(func() { change(t, db, "SET GLOBAL foreign_key_checks = 1") })
		q = "SELECT table_name, '' FROM information_schema.tables WHERE table_schema = DATABASE()"
	case store.Postgres:
		change(t, db, "DROP SCHEMA public CASCADE")
		change(t, db, "CREATE SCHEMA public")
		return nil
	}
	return rows(t, db, q)
}

func change(t *testing.T, db *store.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.RawForTests().Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}
