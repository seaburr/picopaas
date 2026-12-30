// Package storetest gives each test a fresh database with the platform's schema: SQLite, or a new database on the server
// in TEST_DATABASE_URL (mysql+pymysql://root@host/ or postgresql://postgres@host/postgres).
package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
)

var (
	once  sync.Once
	empty []byte // a SQLite file with the schema
)

// New returns the DATABASE_URL of a new database that is dropped when the test ends.
func New(t testing.TB) string {
	t.Helper()
	server := os.Getenv("TEST_DATABASE_URL")
	if server == "" {
		once.Do(func() { // building it takes much longer than copying it
			path := filepath.Join(t.TempDir(), "empty.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			load(t, db, "sqlite")
			if empty, err = os.ReadFile(path); err != nil {
				t.Fatal(err)
			}
		})
		path := filepath.Join(t.TempDir(), "test.db")
		if err := os.WriteFile(path, empty, 0o600); err != nil {
			t.Fatal(err)
		}
		return "sqlite:///" + path
	}
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal("TEST_DATABASE_URL isn't a URL")
	}
	admin := dial(t, u)
	kind, drop := "mysql", ""
	if admin.Dialect == store.Postgres {
		kind, drop = "postgres", " WITH (FORCE)"
	}
	name := "test_" + strings.ToLower(rand.Text())
	if _, err := admin.RawForTests().Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.RawForTests().Exec("DROP DATABASE " + name + drop); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	mine := *u
	mine.Path = "/" + name
	load(t, dial(t, &mine).RawForTests(), kind)
	return mine.String()
}

// SQLiteOnly skips a test that needs SQLite itself, not just any database.
func SQLiteOnly(t testing.TB) {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") != "" {
		t.Skip("uses SQLite's driver; the run without TEST_DATABASE_URL covers it")
	}
}

func dial(t testing.TB, u *url.URL) *store.DB {
	t.Helper()
	db, err := store.Dial(&config.Config{DatabaseURL: u.String()})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func load(t testing.TB, db *sql.DB, kind string) {
	t.Helper()
	defer db.Close()
	_, here, _, _ := runtime.Caller(0)
	schema, err := os.ReadFile(filepath.Join(filepath.Dir(here), "../../../testdata/schema."+kind+".sql"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for s := range strings.SplitSeq(string(schema), ";\n") {
		if strings.TrimSpace(s) == "" {
			continue
		}
		if _, err := conn.ExecContext(context.Background(), s); err != nil {
			t.Fatalf("%v in %.60s", err, s)
		}
	}
}
