package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"

	"github.com/seaburr/picopaas/server/internal/config"
)

// Each database has its own files, numbered alike. The first one makes the tables as Alembic left them; gen_golden.py wrote
// it. On MySQL a file that fails halfway leaves its first half behind, so give a file one schema change.
//
//go:embed migrations
var migrations embed.FS

// lastAlembic is the revision whose tables the first migration makes.
const lastAlembic = "d2b7f0a4c9e6"

var gooseNames = map[Dialect]database.Dialect{SQLite: goose.DialectSQLite3, MySQL: goose.DialectMySQL, Postgres: goose.DialectPostgres}
var folders = map[Dialect]string{SQLite: "migrations/sqlite", MySQL: "migrations/mysql", Postgres: "migrations/postgres"}

// Migrate brings the configured database up to date and returns the names of the files it ran.
func Migrate(ctx context.Context, c *config.Config) ([]string, error) {
	if path, ok := strings.CutPrefix(c.DatabaseURL, "sqlite:///"); ok {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		f.Close()
	}
	db, err := Dial(c)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return db.Migrate(ctx)
}

// Migrate is for one process at a time; a second one waits for the first and then finds nothing left to do.
func (db *DB) Migrate(ctx context.Context) (ran []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	for {
		lock, err := db.TryLock(ctx, "picopaas-migrate")
		if err != nil {
			return nil, err
		}
		if lock != nil {
			defer lock.Release()
			break
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("another process has been migrating this database for too long")
		case <-time.After(time.Second):
		}
	}
	files, err := fs.Sub(migrations, folders[db.Dialect])
	if err != nil {
		return nil, err
	}
	p, err := goose.NewProvider(gooseNames[db.Dialect], db.raw, files)
	if err != nil {
		return nil, err
	}
	now, err := p.GetDBVersion(ctx)
	if err != nil {
		return nil, err
	}
	if now == 0 {
		if err := db.adopt(ctx); err != nil {
			return nil, err
		}
	}
	done, err := p.Up(ctx)
	for _, r := range done {
		ran = append(ran, r.Source.Path)
	}
	return ran, err
}

// adopt records the first migration as done in a database that Alembic made.
func (db *DB) adopt(ctx context.Context) error {
	find := SQL("SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'alembic_version' AND table_schema = DATABASE()")
	switch db.Dialect {
	case SQLite:
		find = "SELECT COUNT(*) FROM sqlite_master WHERE name = 'alembic_version'"
	case Postgres:
		find = "SELECT COUNT(*) FROM information_schema.tables WHERE table_name = 'alembic_version' AND table_schema = current_schema()"
	}
	if n, err := Count(ctx, db, find); err != nil || n == 0 {
		return err
	}
	var at string
	if err := db.QueryRowContext(ctx, "SELECT version_num FROM alembic_version").Scan(&at); err != nil {
		return fmt.Errorf("reading Alembic's revision: %w", err)
	}
	if at != lastAlembic {
		return fmt.Errorf("the database is at Alembic's revision %q, and this version starts from %q: run the last Python version first", at, lastAlembic)
	}
	s, err := database.NewStore(gooseNames[db.Dialect], goose.DefaultTablename)
	if err != nil {
		return err
	}
	return s.Insert(ctx, db.raw, database.InsertRequest{Version: 1})
}
