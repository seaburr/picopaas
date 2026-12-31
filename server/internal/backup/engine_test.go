package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

var start = time.Date(2031, 3, 4, 3, 20, 0, 0, time.UTC) // just after the time for the daily backups

// lab is an engine whose cluster and bucket are made up.
type lab struct {
	*Engine
	*fake
	t     testing.TB
	plain *sql.DB
	left  *int // see storetest.Faulty; nil = any other database
}

func load(t testing.TB, env ...string) *config.Config {
	t.Helper()
	vars := map[string]string{"ENVIRONMENT": "dev", "VOLUMES_ENABLED": "1", "BACKUPS_ENABLED": "1", "BACKUP_KEY_SCOPED": "1", "BACKUP_BUCKET": "the-bucket", "BACKUP_REGION": "nyc3",
		"BACKUP_ENDPOINT": "https://nyc3.example.com", "BACKUP_ACCESS_KEY_ID": "k", "BACKUP_SECRET_ACCESS_KEY": "not-the-password", "BACKUP_MAX_CONCURRENT": "4"}
	for i := 0; i < len(env); i += 2 {
		vars[env[i]] = env[i+1]
	}
	cfg, err := config.Load(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func on(t testing.TB, cfg *config.Config, db *store.DB) *lab {
	f := &fake{image: cfg.Work.Backup.Image}
	l := &lab{Engine: engine(t, cfg, db, f), fake: f, t: t, plain: db.RawForTests()}
	l.Settings.TTL = 0
	return l
}

// calm makes sure that no statement of the test itself fails.
func (l *lab) calm() func() {
	if l.left == nil {
		return func() {}
	}
	was := *l.left
	*l.left = -1
	return func() { *l.left = was }
}

func (l *lab) exec(q string, args ...any) {
	l.t.Helper()
	defer l.calm()()
	if _, err := l.plain.Exec(q, args...); err != nil {
		l.t.Fatalf("%v in %s", err, q)
	}
}

// is compares the first value of a query. NULL is "".
func (l *lab) is(q, want string) {
	l.t.Helper()
	if got := l.one(q); got != want {
		l.t.Errorf("%s\n is %q, not %q", q, got, want)
	}
}

func (l *lab) one(q string) string {
	l.t.Helper()
	defer l.calm()()
	var s sql.NullString
	if err := l.plain.QueryRow(l.sql(q)).Scan(&s); err != nil && !errors.Is(err, sql.ErrNoRows) {
		l.t.Fatalf("%v in %s", err, q)
	}
	return s.String
}

// sql is a statement as the database at hand wants it.
func (l *lab) sql(q string) string {
	if l.DB.Dialect == store.Postgres {
		return strings.ReplaceAll(q, "`", `"`)
	}
	return q
}

func (l *lab) number(q string) (n int64) {
	_, _ = fmt.Sscan(l.one(q), &n)
	return n
}

// fill makes app 1 with everything that can be backed up, and app 2, which is suspended and has a PostgreSQL database.
func (l *lab) fill() {
	token, err := l.Box.Encrypt("not-the-password")
	if err != nil {
		l.t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO users (id, email, password_hash, role, app_limit, created_at) VALUES (1, 'o@example.com', 'x', 'user', 5, '2026-01-01 00:00:00')",
		"INSERT INTO projects (id, name, slug, created_by, status, created_at) VALUES (1, 'P', 'p', 1, 'active', '2026-01-01 00:00:00')",
		"INSERT INTO db_servers (id, name, host, port, admin_user, admin_password_encrypted, max_databases, status, engine, ca_cert, created_at) VALUES " +
			"(1, 's', 'db.example.com', 3306, 'root', 'x', 5, 'active', 'mysql', NULL, '2026-01-01 00:00:00'), (2, 'g', 'pg.example.com', 5432, 'root', 'x', 5, 'active', 'pg', 'a certificate', '2026-01-01 00:00:00')",
		"INSERT INTO apps (id, owner_id, project_id, name, hostname, image, image_digest, port, want_db, want_storage, status, volume_size_gi, volume_phase, created_at) VALUES " +
			"(1, 1, 1, 'My app', 'h1', 'example/app:v1', 'sha256:one', 8080, TRUE, TRUE, 'running', 1, 'Bound', '2026-01-01 00:00:00'), (2, 1, 1, 'b', 'h2', 'b', NULL, 80, TRUE, FALSE, 'suspended', NULL, NULL, '2026-01-01 00:00:00')",
		"INSERT INTO app_databases (app_id, db_server_id, db_name, db_user, password_encrypted, size_bytes, over_quota, created_at) VALUES " +
			"(1, 1, 'app_1', 'app_1', '" + token + "', 0, FALSE, '2026-01-01 00:00:00'), (2, 2, 'app_2', 'app_2', '" + token + "', 0, FALSE, '2026-01-01 00:00:00')",
		"INSERT INTO app_storage (app_id, bucket, endpoint, region, access_key, secret_key_encrypted, size_bytes, over_quota, created_at) VALUES (1, 'pp-1', 'https://nyc3.example.com', 'nyc3', 'a', '" + token + "', 5, FALSE, '2026-01-01 00:00:00')",
		"INSERT INTO app_backup_config (app_id, enabled, schedule, admin_disabled, db_repo_bytes, vol_repo_bytes, bucket_repo_bytes, created_at) VALUES (2, FALSE, 'off', FALSE, 0, 0, 0, '2026-01-01 00:00:00')",
	} {
		l.exec(q)
	}
	l.setting("backups_enabled_default", "1")
	l.setting("backup_max_held_per_app", "2")
}

func (l *lab) setting(key, value string) {
	l.t.Helper()
	k := map[bool]string{true: `"key"`, false: "`key`"}[l.DB.Dialect == store.Postgres]
	l.exec("DELETE FROM platform_settings WHERE " + k + " = '" + key + "'")
	l.exec("INSERT INTO platform_settings (" + k + ", value, updated_at) VALUES ('" + key + "', '" + value + "', '2026-01-01 00:00:00')")
}

func good(id string) *end {
	return &end{"succeeded", []string{`PICOPAAS_RESULT {"snapshot_id":"` + id + `","bytes_added":10,"repo_bytes":100,"used_bytes":50,"bytes":7}`}}
}

func failed(text string) *end { return &end{"failed", []string{"PICOPAAS_ERROR " + text}} }

const (
	lastSet  = "SELECT MAX(id) FROM backup_sets"
	lastGood = "SELECT MAX(id) FROM backup_runs WHERE app_id = 1 AND status = 'succeeded' AND kind = 'db' AND `trigger` IN ('scheduled', 'manual', 'final')"
	queued   = "SELECT COUNT(*) FROM backup_runs WHERE status = 'queued'"
	going    = "SELECT COUNT(*) FROM backup_runs WHERE status = 'running'"
)

func (l *lab) run(q string) *store.BackupRun {
	defer l.calm()()
	r, err := store.OneBackupRun(context.Background(), l.DB, "id = ?", l.number(q))
	if err != nil {
		l.t.Fatal(err)
	}
	if r == nil {
		return &store.BackupRun{AppID: 1}
	}
	return r
}

type chapter struct {
	name string
	at   time.Duration // after the start
	jobs *end          // how all jobs are doing
	do   func(ctx context.Context, l *lab, now time.Time) error
	is   []string // queries, each with its answer behind it
}

func tick(ctx context.Context, l *lab, now time.Time) error { return l.Tick(ctx, now) }
func sweep(ctx context.Context, l *lab, now time.Time) error {
	_, err := l.Sweep(ctx, now)
	return err
}

// story is some weeks of two apps' backups. Each part is one thing that somebody asks for, or one round of the platform's work.
var story = []chapter{
	{"the first ones start", 0, nil, tick, []string{going, "3", "SELECT status FROM platform_backup_runs", "running", "SELECT COUNT(*) FROM app_backup_config WHERE repo_password_enc IS NOT NULL", "1",
		"SELECT COUNT(*) FROM apps WHERE volume_stat_job IS NOT NULL", "0"}},
	{"they go on", time.Minute, &end{State: "running"}, tick, []string{going, "3"}},
	{"they end", 2 * time.Minute, good("aaaaaaaa"), tick, []string{"SELECT COUNT(*) FROM backup_runs WHERE status = 'succeeded'", "3", "SELECT last_status FROM app_backup_config WHERE app_id = 1", "succeeded",
		"SELECT db_repo_bytes FROM app_backup_config WHERE app_id = 1", "100", "SELECT volume_used_bytes FROM apps WHERE id = 1", "50", "SELECT status FROM backup_runs WHERE `trigger` = 'prune'", "running",
		"SELECT snapshot_id FROM platform_backup_runs", "aaaaaaaa"}},
	{"the volume's old ones are removed", 3 * time.Minute, good(""), tick, []string{going, "0", "SELECT COUNT(*) FROM audit_log WHERE action = 'backup.pruned'", "3"}},
	{"a download of a part", 4 * time.Minute, nil, func(ctx context.Context, l *lab, now time.Time) error {
		r, made, err := l.Export(ctx, 1, l.run(lastGood), store.At(now))
		if err == nil && (!made || FileName("My app!", r) != fmt.Sprintf("My_app-db-backup%d.sql.gz", r.Source.Int64)) {
			l.t.Error(made, FileName("My app!", r))
		}
		return err
	}, []string{queued, "1"}},
	{"it starts", 4 * time.Minute, nil, tick, []string{going, "1"}},
	{"it's ready", 5 * time.Minute, good(""), tick, []string{"SELECT bytes_added FROM backup_runs WHERE `trigger` = 'export'", "7"}},
	{"the same one again", 6 * time.Minute, nil, func(ctx context.Context, l *lab, now time.Time) error {
		r, made, err := l.Export(ctx, 1, l.run(lastGood), store.At(now))
		if err == nil && (made || l.ExportState(r, now) != "ready" || l.ExportState(r, now.Add(time.Hour)) != "expired") {
			l.t.Error(made, l.ExportState(r, now))
		}
		return err
	}, []string{queued, "0"}},
	{"a download of all", 7 * time.Minute, nil, func(ctx context.Context, l *lab, now time.Time) error {
		r, _, err := l.ExportSet(ctx, 1, l.number(lastSet), store.At(now))
		if err == nil && (FileName("..", r) != fmt.Sprintf("app-backup%d.tar.gz", r.Set.Int64) || l.ExportState(r, now) != "queued") {
			l.t.Error(FileName("..", r))
		}
		return err
	}, []string{queued, "1"}},
	{"that starts", 7 * time.Minute, nil, tick, []string{going, "1"}},
	{"a job is lost", 8 * time.Minute, nil, tick, []string{"SELECT error FROM backup_runs WHERE kind = 'package'", interrupted}},
	{"a restore", 10 * time.Minute, nil, func(ctx context.Context, l *lab, now time.Time) error {
		_, _, err := l.Restore(ctx, 1, l.number(lastGood), now)
		return err
	}, []string{queued, "2"}},
	{"a backup first", 10 * time.Minute, nil, tick, []string{going, "1", queued, "1"}},
	{"then the restore", 11 * time.Minute, good("bbbbbbbb"), tick, []string{"SELECT status FROM backup_runs WHERE `trigger` = 'restore'", "running"}},
	{"it's done", 12 * time.Minute, good(""), tick, []string{"SELECT status FROM backup_runs WHERE `trigger` = 'restore'", "succeeded"}},
	{"into another app", 13 * time.Minute, nil, func(ctx context.Context, l *lab, now time.Time) error {
		apps, err := store.AnyApps(ctx, l.DB, "id = ?", 2)
		if err == nil {
			_, err = l.RestoreInto(ctx, l.run(lastGood), apps[0], false, now)
		}
		return err
	}, []string{queued, "1"}},
	{"that starts too", 13 * time.Minute, nil, tick, []string{going, "1"}},
	{"its snapshot is gone", 14 * time.Minute, failed("snapshot not found"), tick, []string{"SELECT COUNT(*) FROM backup_runs WHERE snapshot_expired_at IS NOT NULL", "1"}},
	{"a part is deleted", 15 * time.Minute, nil, func(ctx context.Context, l *lab, now time.Time) error {
		_, gone, err := l.Delete(ctx, 1, l.number("SELECT MIN(id) FROM backup_runs WHERE kind = 'db'"), store.At(now))
		if err == nil && len(gone) != 1 {
			l.t.Error("its download is still there")
		}
		return err
	}, []string{"SELECT COUNT(*) FROM backup_runs WHERE status = 'deleting'", "1", "SELECT status FROM backup_runs WHERE `trigger` = 'export' AND kind = 'db'", "expired"}},
	{"its job starts", 15 * time.Minute, nil, tick, []string{going, "1"}},
	{"it can't be", 16 * time.Minute, failed("no way"), tick, []string{"SELECT COUNT(*) FROM backup_runs WHERE status = 'deleting'", "0", "SELECT COUNT(*) FROM app_events WHERE kind = 'backup_failed'", "1"}},
	{"the platform's own", 17 * time.Minute, nil, func(ctx context.Context, l *lab, now time.Time) error {
		_, err := l.BackUpPlatform(ctx, "manual", store.At(now))
		if err != nil {
			return err
		}
		if r, err := l.BackUpPlatform(ctx, "manual", store.At(now)); r != nil || err != nil {
			return cmpErr(err, "two at once")
		}
		src, err := store.OnePlatformBackup(ctx, l.DB, "status = 'succeeded'")
		if err != nil {
			return err
		}
		x, made, err := l.ExportPlatform(ctx, src, 1, store.At(now))
		if err == nil && (!made || PlatformExportState(x, now) != "queued" || PlatformExportKey(x) == "") {
			l.t.Error(made, PlatformExportState(x, now))
		}
		return err
	}, []string{"SELECT COUNT(*) FROM platform_backup_runs WHERE status = 'queued'", "2"}},
	{"both start", 17 * time.Minute, nil, tick, []string{"SELECT COUNT(*) FROM platform_backup_runs WHERE status = 'running'", "2"}},
	{"one trips over a lock", 18 * time.Minute, failed("retention cleanup failed: repository is already locked"), tick, []string{"SELECT COUNT(*) FROM platform_backup_runs WHERE `trigger` = 'prune'", "1"}},
	{"the next day", 25 * time.Hour, good("cccccccc"), tick, []string{going, "3", "SELECT COUNT(*) FROM backup_sets", "3"}},
	{"that has locks as well", 25*time.Hour + time.Minute, failed("retention cleanup failed: repository is already locked"), tick, []string{"SELECT COUNT(*) FROM backup_runs WHERE `trigger` = 'prune' AND status = 'running'", "2",
		"SELECT last_status FROM app_backup_config WHERE app_id = 1", "failed"}},
	{"they are removed", 25*time.Hour + 2*time.Minute, good(""), tick, []string{"SELECT COUNT(*) FROM backup_sets WHERE delete_status = 'deleted'", "1"}}, // the failed one, to make room
	{"the day after", 50 * time.Hour, good("dddddddd"), tick, []string{going, "3"}},
	{"these are good", 50*time.Hour + time.Minute, good("dddddddd"), tick, []string{going, "1"}},
	{"a backup is one too many", 50*time.Hour + 2*time.Minute, good(""), tick, []string{"SELECT COUNT(*) FROM backup_sets WHERE delete_status = 'deleting'", "1"}},
	{"nobody finishes that", 50*time.Hour + 3*time.Minute, &end{State: "running"}, tick, []string{"SELECT COUNT(*) FROM backup_runs WHERE status = 'deleting'", "3"}},
	{"a sweep ends it", 52 * time.Hour, &end{State: "running"}, sweep, []string{going, "0", "SELECT COUNT(*) FROM backup_runs WHERE status = 'deleting'", "0"}},
	{"a whole one is deleted", 53 * time.Hour, nil, func(ctx context.Context, l *lab, now time.Time) error {
		_, _, err := l.DeleteSet(ctx, 1, l.number("SELECT MIN(id) FROM backup_sets"), store.At(now))
		return err
	}, []string{"SELECT COUNT(*) FROM backup_runs WHERE status = 'deleting'", "3"}},
	{"its jobs", 53 * time.Hour, nil, tick, []string{going, "3"}},
	{"it's gone", 53*time.Hour + time.Minute, good(""), tick, []string{"SELECT COUNT(*) FROM backup_sets WHERE delete_status = 'deleted'", "2"}},
	{"a deletion that everybody forgot", 55 * time.Hour, nil, func(ctx context.Context, l *lab, now time.Time) error {
		if _, err := l.DB.ExecContext(ctx, "UPDATE backup_runs SET status = 'deleting' WHERE status = 'succeeded' AND kind = 'volume' AND `trigger` = 'scheduled'"); err != nil {
			return err
		}
		if _, err := l.DB.ExecContext(ctx, "INSERT INTO backup_sets (app_id, `trigger`, created_at) VALUES (1, 'manual', ?)", store.At(start)); err != nil {
			return err
		}
		return sweep(ctx, l, now)
	}, []string{"SELECT COUNT(*) FROM backup_runs WHERE status = 'deleting'", "0", "SELECT COUNT(*) FROM app_events WHERE message LIKE '%was interrupted%'", "1"}},
	{"the app is deleted", 56 * time.Hour, nil, func(ctx context.Context, l *lab, now time.Time) error {
		if _, err := l.DB.ExecContext(ctx, "UPDATE apps SET deleted_at = ? WHERE id = 1", store.At(now)); err != nil {
			return err
		}
		return final(ctx, l, now, false)
	}, []string{"SELECT COUNT(*) FROM backup_runs WHERE `trigger` = 'final' AND status = 'queued'", "3"}},
	{"its last backup", 56 * time.Hour, nil, tick, []string{going, "3"}},
	{"is waited for", 56*time.Hour + time.Minute, nil, func(ctx context.Context, l *lab, now time.Time) error { return final(ctx, l, now, false) }, nil},
	{"but not forever", 59 * time.Hour, nil, func(ctx context.Context, l *lab, now time.Time) error { return final(ctx, l, now, true) },
		[]string{going, "0", "SELECT COUNT(*) FROM app_backup_config WHERE deleted_retention_until IS NOT NULL", "1"}},
	{"its repositories go", 20 * day, nil, tick, []string{"SELECT COUNT(*) FROM backup_runs WHERE `trigger` = 'purge' AND status = 'running'", "3"}},
	{"not all of them", 20*day + time.Minute, failed("no"), tick, []string{"SELECT COUNT(*) FROM app_backup_config WHERE purged_at IS NULL AND app_id = 1", "1"}},
	{"so again", 22 * day, nil, tick, []string{"SELECT COUNT(*) FROM backup_runs WHERE `trigger` = 'purge' AND status = 'running'", "3"}},
	{"all of them", 22*day + time.Minute, good(""), tick, []string{"SELECT COUNT(*) FROM app_backup_config WHERE purged_at IS NOT NULL", "1", "SELECT db_repo_bytes FROM app_backup_config WHERE app_id = 1", "0"}},
	{"nothing is left to do", 23 * day, nil, func(ctx context.Context, l *lab, now time.Time) error { return final(ctx, l, now, true) }, []string{queued, "0"}},
}

func cmpErr(err error, text string) error {
	if err != nil {
		return err
	}
	return errors.New(text)
}

func final(ctx context.Context, l *lab, now time.Time, over bool) error {
	apps, err := store.AnyApps(ctx, l.DB, "id = ?", 1)
	if err != nil {
		return err
	}
	all, err := store.Deploys(ctx, l.DB, apps)
	if err != nil {
		return err
	}
	if done, err := l.Final(ctx, all[0], now); err != nil || done != over {
		return cmpErr(err, fmt.Sprintf("over: %v", done))
	}
	return nil
}

func (l *lab) play(p *chapter) error {
	l.fake.all = p.jobs
	return p.do(context.Background(), l, start.Add(p.at))
}

const platformURL = "mysql://pico:not-the-password@db.example.com/platform"

func TestStory(t *testing.T) {
	t.Parallel()
	cfg := load(t, "DATABASE_URL", storetest.New(t))
	db, err := store.Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg.DatabaseURL = platformURL
	l := on(t, cfg, db)
	l.fill()
	for _, p := range story {
		if err := l.play(&p); err != nil {
			t.Fatalf("%s: %v", p.name, err)
		}
		for i := 0; i < len(p.is); i += 2 {
			l.is(p.is[i], p.is[i+1])
		}
		if t.Failed() {
			t.Fatal("after:", p.name)
		}
	}
}

// Every statement of every part fails once. Whatever is left behind, the next rounds must clean it up by themselves.
func TestDatabaseFailures(t *testing.T) {
	storetest.SQLiteOnly(t)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	path := strings.TrimPrefix(storetest.New(t), "sqlite:///")
	cfg := load(t)
	cfg.DatabaseURL = platformURL
	open := func(t testing.TB, path string, left *int) *lab {
		l := on(t, cfg, storetest.Faulty(path, left))
		l.left = left
		return l
	}
	never := -1
	l := open(t, path, &never)
	l.fill()
	l.DB.Close()
	for _, p := range story {
		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			path, seen := filepath.Join(t.TempDir(), "x.db"), map[string]bool{}
			for n := 1; ; n++ {
				if err := errors.Join(os.WriteFile(path, file, 0o600), os.RemoveAll(path+"-journal")); err != nil {
					t.Fatal(err)
				}
				left := n
				l := open(t, path, &left)
				err := l.play(&p)
				reached := left <= 0
				left = -1
				if _, refused := errors.AsType[*Refusal](err); refused || err != nil && !errors.Is(err, storetest.ErrInjected) {
					t.Errorf("statement %d: %v", n, err)
				}
				if s := l.state(); !seen[s] { // failing to read leaves the same behind as failing to read something else before that
					seen[s] = true
					l.recovers(start.Add(p.at), n)
				}
				l.DB.Close()
				if !reached || t.Failed() {
					return
				}
			}
		})
		l := open(t, path, &never)
		if err := l.play(&p); err != nil {
			t.Fatalf("%s: %v", p.name, err)
		}
		l.DB.Close()
	}
}

// state is everything that later rounds depend on.
func (l *lab) state() string {
	var out []string
	for _, q := range []string{
		"SELECT GROUP_CONCAT(id || status || COALESCE(job_name, '-') || COALESCE(finished_at, '-') || COALESCE(snapshot_expired_at, '-') || COALESCE(export_key, '-')) FROM backup_runs",
		"SELECT GROUP_CONCAT(id || COALESCE(delete_status, '-')) FROM backup_sets",
		"SELECT GROUP_CONCAT(id || status || COALESCE(job_name, '-')) FROM platform_backup_runs",
		"SELECT GROUP_CONCAT(app_id || (repo_password_enc IS NULL) || COALESCE(next_backup_at, '-') || COALESCE(last_backup_at, '-') || COALESCE(deleted_retention_until, '-') || COALESCE(purged_at, '-')) FROM app_backup_config",
		"SELECT GROUP_CONCAT(app_id || dedupe_key) FROM app_events",
		"SELECT GROUP_CONCAT(id || COALESCE(volume_stat_job, '-') || COALESCE(volume_stat_at, '-') || COALESCE(deleted_at, '-')) FROM apps",
	} {
		out = append(out, l.one(q))
	}
	return strings.Join(out, "\n")
}

// recovers checks that nothing is stuck a day after all jobs are gone.
func (l *lab) recovers(now time.Time, n int) {
	l.t.Helper()
	ctx := context.Background()
	l.fake.all = nil
	l.exec("UPDATE app_backup_config SET schedule = 'off'")
	l.setting("backup_max_held_per_app", "50") // no new work
	for _, after := range []time.Duration{26 * time.Hour, 27 * time.Hour, 28 * time.Hour} {
		if err := errors.Join(l.Tick(ctx, now.Add(after)), sweep(ctx, l, now.Add(after))); err != nil {
			l.t.Errorf("after statement %d: %v", n, err)
		}
	}
	for _, q := range []string{"SELECT COUNT(*) FROM backup_runs WHERE status IN ('running', 'deleting') AND `trigger` != 'purge'", "SELECT COUNT(*) FROM backup_sets WHERE delete_status = 'deleting'",
		"SELECT COUNT(*) FROM backup_runs WHERE status = 'queued' AND `trigger` != 'purge'", "SELECT COUNT(*) FROM app_events GROUP BY app_id, dedupe_key HAVING COUNT(*) > 1"} {
		if got := l.number(q); got != 0 {
			l.t.Errorf("after statement %d: %d for %s", n, got, q)
		}
	}
}
