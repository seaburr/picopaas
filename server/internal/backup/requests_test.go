package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// backedUp is a lab in which the first backup of app 1 is done, and some minutes later.
func backedUp(t testing.TB, env ...string) (*lab, time.Time) {
	t.Helper()
	cfg := load(t, append([]string{"DATABASE_URL", storetest.New(t)}, env...)...)
	db, err := store.Dial(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg.DatabaseURL = platformURL
	l := on(t, cfg, db)
	l.fill()
	for i, jobs := range []*end{nil, good("aaaaaaaa"), good("")} {
		l.fake.all = jobs
		if err := l.Tick(t.Context(), start.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	l.is(going, "0")
	return l, start.Add(5 * time.Minute)
}

const (
	dbRun     = "(SELECT id FROM (SELECT MIN(id) AS id FROM backup_runs WHERE kind = 'db') x)"
	otherWork = "INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at) VALUES (1, 'db', 'manual', 'queued', '2031-03-04 03:22:00')"
)

func TestRefusals(t *testing.T) {
	t.Parallel()
	into := func(app int64, over bool) func(context.Context, *lab, time.Time) error {
		return func(ctx context.Context, l *lab, now time.Time) error {
			apps, err := store.AnyApps(ctx, l.DB, "id = ?", app)
			if err != nil {
				return err
			}
			from := l.run("SELECT MIN(id) FROM backup_runs WHERE kind = 'db'")
			_, err = l.RestoreInto(ctx, from, apps[0], over, now)
			return err
		}
	}
	bucketInto := func(ctx context.Context, l *lab, now time.Time) error {
		apps, err := store.AnyApps(ctx, l.DB, "id = ?", 2)
		if err == nil {
			_, err = l.RestoreInto(ctx, l.run("SELECT MIN(id) FROM backup_runs WHERE kind = 'bucket'"), apps[0], false, now)
		}
		return err
	}
	restore := func(ctx context.Context, l *lab, now time.Time) error {
		_, _, err := l.Restore(ctx, 1, l.number("SELECT MIN(id) FROM backup_runs WHERE kind = 'db'"), now)
		return err
	}
	remove := func(ctx context.Context, l *lab, now time.Time) error {
		_, _, err := l.Delete(ctx, 1, l.number("SELECT MIN(id) FROM backup_runs WHERE kind = 'db'"), store.At(now))
		return err
	}
	removeSet := func(ctx context.Context, l *lab, now time.Time) error {
		_, _, err := l.DeleteSet(ctx, 1, l.number(lastSet), store.At(now))
		return err
	}
	export := func(ctx context.Context, l *lab, now time.Time) error {
		_, _, err := l.Export(ctx, 1, l.run("SELECT MIN(id) FROM backup_runs WHERE kind = 'db'"), store.At(now))
		return err
	}
	exportSet := func(ctx context.Context, l *lab, now time.Time) error {
		_, _, err := l.ExportSet(ctx, 1, l.number(lastSet), store.At(now))
		return err
	}
	platform := func(ctx context.Context, l *lab, now time.Time) error {
		src, err := store.OnePlatformBackup(ctx, l.DB, "`trigger` != 'export'")
		if err == nil {
			_, _, err = l.ExportPlatform(ctx, src, 1, store.At(now))
		}
		return err
	}
	unsafe := func(do func(context.Context, *lab, time.Time) error) func(context.Context, *lab, time.Time) error {
		return func(ctx context.Context, l *lab, now time.Time) error {
			l.Config.Work.Backup.Prefix = "exports/"
			return do(ctx, l, now)
		}
	}
	const (
		purged    = "UPDATE app_backup_config SET purged_at = '2031-03-04 03:00:00'"
		lost      = "UPDATE backup_runs SET status = 'failed', snapshot_id = NULL WHERE kind = 'db'"
		expired   = "UPDATE backup_runs SET snapshot_expired_at = '2031-03-04 03:00:00'"
		deleting  = "UPDATE backup_runs SET status = 'deleting' WHERE kind = 'db'"
		suspended = "UPDATE apps SET status = 'suspended' WHERE id = 1"
		stopped   = "UPDATE projects SET status = 'suspended'"
		noDB      = "DELETE FROM app_databases"
		full      = "UPDATE app_backup_config SET max_bytes_override = 5 WHERE app_id = 1"
		download  = "INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at, finished_at, export_key, set_id) VALUES (1, 'package', 'export', 'STATUS', '2031-03-04 03:22:00', '2031-03-04 03:23:00', 'exports/1/9.tar.gz', 1)"
		forAdmin  = "INSERT INTO platform_backup_runs (`trigger`, status, created_at) VALUES ('export', 'STATUS', '2031-03-04 03:22:00')"
	)
	as := func(q, status string) string { return strings.Replace(q, "STATUS", status, 1) }
	for _, x := range []struct {
		what   string
		do     func(context.Context, *lab, time.Time) error
		status int
		text   string
		before []string
	}{
		{"into, project suspended", into(2, false), 403, "project is suspended", []string{stopped}},
		{"into, a purge", into(2, false), 422, unfitText, []string{"UPDATE backup_runs SET `trigger` = 'purge'"}},
		{"into, unfinished", into(2, false), 422, unfinishedText, []string{lost}},
		{"into, expired", into(2, false), 409, expiredText, []string{expired}},
		{"into, purged", into(2, false), 410, purgedText, []string{purged}},
		{"into itself", into(1, false), 409, "would overwrite", nil},
		{"into itself while it runs", into(1, true), 409, "Suspend the app first", nil},
		{"into no database", into(2, false), 422, "has no database", []string{noDB}},
		{"into no bucket", bucketInto, 422, "has no blob storage", nil},
		{"into, busy", into(1, true), 409, "for the target app", []string{suspended, otherWork}},
		{"restore, suspended", restore, 403, "app is suspended", []string{suspended}},
		{"restore, project suspended", restore, 403, "project is suspended", []string{stopped}},
		{"restore nothing", func(ctx context.Context, l *lab, now time.Time) error {
			_, _, err := l.Restore(ctx, 1, 999, now)
			return err
		}, 404, noRunText, nil},
		{"restore a volume", restore, 422, unfitText, []string{"UPDATE backup_runs SET `trigger` = 'purge'"}},
		{"restore, deleting", restore, 409, "being deleted", []string{deleting}},
		{"restore, unfinished", restore, 422, unfinishedText, []string{lost}},
		{"restore, expired", restore, 409, expiredText, []string{expired}},
		{"restore, purged", restore, 410, purgedText, []string{purged}},
		{"restore, locked", restore, 403, lockedText, []string{"UPDATE app_backup_config SET admin_disabled = TRUE"}},
		{"restore, no database", restore, 422, "has no database", []string{noDB}},
		{"restore, busy", restore, 409, "for this app", []string{otherWork}},
		{"restore, too often", restore, 429, "3 times per day", []string{"INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at) VALUES (1, 'db', 'restore', 'failed', '2031-03-04 03:00:00'), " +
			"(1, 'db', 'restore', 'failed', '2031-03-04 03:01:00'), (1, 'db', 'restore', 'failed', '2031-03-04 03:02:00')"}},
		{"restore, no room", restore, 409, "no room", []string{full}},
		{"restore, platform full", func(ctx context.Context, l *lab, now time.Time) error {
			l.setting("backup_max_bytes_total", "1")
			return restore(ctx, l, now)
		}, 409, platformFull, nil},
		{"restore, bucket full", func(ctx context.Context, l *lab, now time.Time) error {
			_, _, err := l.Restore(ctx, 1, l.number("SELECT MIN(id) FROM backup_runs WHERE kind = 'bucket'"), now)
			return err
		}, 422, "over its quota", []string{"UPDATE app_storage SET over_quota = TRUE"}},
		{"restore, never allowed", func(ctx context.Context, l *lab, now time.Time) error {
			l.Config.Work.Backup.RestoresPerDay = 0
			return restore(ctx, l, now)
		}, 429, "0 times per day", nil},
		{"delete, deleting", remove, 409, "already being deleted", []string{deleting}},
		{"delete, unfinished", remove, 422, "Only a finished", []string{lost}},
		{"delete, busy", remove, 409, "database backups", []string{otherWork}},
		{"delete, purged", remove, 410, purgedText, []string{purged}},
		{"delete, being downloaded", remove, 409, "download of that backup", []string{as(download, "running")}},
		{"delete, bucket out of reach", func(ctx context.Context, l *lab, now time.Time) error {
			l.Broken = []string{"delete"}
			return remove(ctx, l, now)
		}, 503, "couldn't remove", []string{as(download, "succeeded")}},
		{"delete set of another app", func(ctx context.Context, l *lab, now time.Time) error {
			_, _, err := l.DeleteSet(ctx, 1, 999, store.At(now))
			return err
		}, 404, noSetText, nil},
		{"delete set, deleting", removeSet, 409, "already being deleted", []string{deleting}},
		{"delete set, running", removeSet, 409, "still being taken", []string{"UPDATE backup_runs SET status = 'running' WHERE kind = 'bucket'"}},
		{"delete set, busy", removeSet, 409, "database backups", []string{otherWork}},
		{"delete set, being downloaded", removeSet, 409, "download of that backup", []string{as(download, "queued")}},
		{"export, unsafe", unsafe(export), 503, noDownloadsText, nil},
		{"export, a prune", func(ctx context.Context, l *lab, now time.Time) error {
			_, _, err := l.Export(ctx, 1, l.run("SELECT MIN(id) FROM backup_runs WHERE `trigger` = 'prune'"), store.At(now))
			return err
		}, 422, "Only database", nil},
		{"export, unfinished", export, 422, "nothing to download", []string{lost}},
		{"export, busy", export, 409, "Another download", []string{as(download, "running")}},
		{"export, too often", export, 429, "per hour", []string{as(download, "succeeded"), as(download, "succeeded"), as(download, "succeeded"), as(download, "succeeded"), as(download, "succeeded"), as(download, "succeeded")}},
		{"export set, unsafe", unsafe(exportSet), 503, noDownloadsText, nil},
		{"export set of another app", func(ctx context.Context, l *lab, now time.Time) error {
			_, _, err := l.ExportSet(ctx, 2, 1, store.At(now))
			return err
		}, 404, noSetText, nil},
		{"export set, running", exportSet, 409, "still being taken", []string{"UPDATE backup_runs SET status = 'running' WHERE kind = 'db'"}},
		{"export set, unfinished", exportSet, 422, "No part", []string{"UPDATE backup_runs SET status = 'failed'"}},
		{"platform export, unsafe", unsafe(platform), 503, "available", nil},
		{"platform export, unfinished", platform, 422, "nothing to download", []string{"UPDATE platform_backup_runs SET status = 'failed'"}},
		{"platform export, busy", platform, 409, "Another platform download", []string{as(forAdmin, "running")}},
		{"platform export, too often", platform, 429, "per hour", []string{as(forAdmin, "succeeded"), as(forAdmin, "succeeded"), as(forAdmin, "succeeded"), as(forAdmin, "succeeded"), as(forAdmin, "succeeded"), as(forAdmin, "succeeded")}},
	} {
		t.Run(x.what, func(t *testing.T) {
			t.Parallel()
			l, now := backedUp(t)
			for _, q := range x.before {
				l.exec(l.sql(q))
			}
			count := "SELECT COUNT(*) FROM backup_runs"
			before := l.one(count)
			err := x.do(t.Context(), l, now)
			r, ok := errors.AsType[*Refusal](err)
			if !ok || r.Status != x.status || !strings.Contains(r.Error(), x.text) || (r.Wait > 0) != (x.status == 429) {
				t.Errorf("%v (%+v), not %d %s", err, r, x.status, x.text)
			}
			l.is(count, before)
		})
	}
}

// Each trouble keeps something from being done. What the owner reads about it says enough, and nothing more.
func TestTroubles(t *testing.T) {
	t.Parallel()
	const lastError = "SELECT error FROM backup_runs WHERE status = 'failed' ORDER BY id DESC LIMIT 1"
	due := func(ctx context.Context, l *lab, now time.Time) { // the next day's backups, as far as they get
		if err := errors.Join(l.Tick(ctx, now.Add(day)), l.Tick(ctx, now.Add(day+time.Minute))); err != nil {
			l.t.Error(err)
		}
	}
	add := func(kind, trigger, more, values string) string {
		return "INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at" + more + ") VALUES (1, '" + kind + "', '" + trigger + "', 'queued', '2031-03-05 03:22:00'" + values + ")"
	}
	never := "UPDATE app_backup_config SET schedule = 'off'"
	for what, x := range map[string]struct {
		before []string
		do     func(*lab)
		q      string
		want   string
	}{
		"password":          {[]string{"UPDATE app_backup_config SET repo_password_enc = 'x'"}, nil, lastError, "the stored backup password can't be read (platform key changed)"},
		"database password": {[]string{"UPDATE app_databases SET password_encrypted = 'x'", "UPDATE backup_runs SET kind = 'db'", never, add("db", "manual", "", "")}, nil, lastError, "the database credentials can't be read (platform key changed)"},
		"bucket password":   {[]string{"UPDATE app_storage SET secret_key_encrypted = 'x'", never, add("bucket", "manual", "", "")}, nil, lastError, "the storage credentials can't be read (platform key changed)"},
		"no bucket":         {[]string{"DELETE FROM app_storage", never, add("bucket", "manual", "", "")}, nil, lastError, "the app has no blob storage"},
		"no database":       {[]string{"DELETE FROM app_databases", never, add("db", "manual", "", "")}, nil, lastError, "the app has no database"},
		"big bucket":        {[]string{"UPDATE app_storage SET size_bytes = 5000000000", never, add("bucket", "manual", "", "")}, nil, lastError, "the bucket is larger than the 512 MB a backup can copy"},
		"no volume":         {[]string{"UPDATE apps SET volume_size_gi = NULL", never, add("volume", "manual", "", "")}, nil, lastError, "the app has no volume"},
		"no volume yet":     {[]string{"UPDATE apps SET volume_phase = 'Pending'", never, add("volume", "manual", "", "")}, nil, lastError, "the volume isn't ready yet"},
		"no key for them":   {[]string{never, add("volume", "manual", "", "")}, func(l *lab) { l.Config.Work.VolumeBackups = false }, lastError, needsKey},
		"locked":            {[]string{"UPDATE app_backup_config SET admin_disabled = TRUE", add("db", "manual", "", "")}, nil, lastError, lockedText},
		"app full":          {[]string{"UPDATE app_backup_config SET max_bytes_override = 300 WHERE app_id = 1"}, nil, "SELECT error FROM backup_runs WHERE status = 'failed' AND `trigger` = 'scheduled' ORDER BY id DESC LIMIT 1", ""}, // the oldest goes first
		"platform full":     {nil, func(l *lab) { l.setting("backup_max_bytes_total", "1") }, lastError, platformFull},
		"nothing starts":    {nil, func(l *lab) { l.Broken = []string{"start", "status", "cleanup", "sweep", "exports"} }, lastError, notStarted},
		"no answers":        {nil, func(l *lab) { l.Broken = []string{"status", "allow"} }, going, "3"},
		"restore, gone":     {[]string{never, add("db", "restore", "", "")}, nil, lastError, "the backup to restore is gone"},
		"restore, purged":   {[]string{never, "UPDATE app_backup_config SET purged_at = '2031-03-04 03:22:00'", add("db", "restore", ", source_run_id", ", "+dbRun)}, nil, lastError, "the backup to restore is gone"},
		"restore, running":  {[]string{never, add("db", "restore", ", source_run_id", ", "+dbRun)}, nil, lastError, "the app is no longer suspended"},
		"restore, project":  {[]string{never, "UPDATE projects SET status = 'suspended'", add("db", "restore", ", source_run_id", ", "+dbRun)}, nil, lastError, "the target app's project was suspended after this restore was queued"},
		"restore, no safety": {[]string{never, "INSERT INTO backup_sets (id, app_id, `trigger`, created_at) VALUES (70, 1, 'manual', '2031-03-04 03:22:00')",
			add("db", "restore", ", source_run_id, set_id", ", "+dbRun+", 70")}, nil, lastError, "the safety backup taken before the restore did not finish, so nothing was restored"},
		"restore, suspended": {[]string{never, "UPDATE apps SET status = 'suspended'", add("db", "restore", ", source_run_id, set_id", ", "+dbRun+", 1")}, nil, lastError, "the app was suspended after this restore was queued"},
		"delete, gone":       {[]string{never, add("db", "delete", "", "")}, nil, lastError, "the backup to delete is gone"},
		"export, gone":       {[]string{never, add("db", "export", ", source_run_id", ", "+dbRun)}, nil, lastError, nothingLeft},
		"package, gone":      {[]string{never, add("package", "export", "", "")}, nil, lastError, nothingLeft},
		"package, empty": {[]string{never, "INSERT INTO backup_sets (id, app_id, `trigger`, created_at) VALUES (70, 1, 'manual', '2031-03-04 03:22:00')", add("package", "export", ", set_id, export_key", ", 70, 'exports/1/1.tar.gz'")},
			nil, lastError, nothingLeft},
		"app deleted":          {[]string{"UPDATE apps SET deleted_at = '2031-03-05 03:22:00' WHERE id = 1", add("db", "manual", "", "")}, nil, lastError, "the app was deleted"},
		"platform password":    {nil, func(l *lab) { l.setting(platformPassword, "x") }, "SELECT error FROM platform_backup_runs WHERE status = 'failed'", "the stored platform backup password can't be read (platform key changed)"},
		"platform export":      {[]string{"INSERT INTO platform_backup_runs (`trigger`, status, created_at) VALUES ('export', 'queued', '2031-03-05 03:22:00')"}, nil, "SELECT error FROM platform_backup_runs WHERE `trigger` = 'export'", nothingLeft},
		"platform address":     {nil, func(l *lab) { l.Config.DatabaseURL = "mysql://db.example.com/x" }, "SELECT error FROM platform_backup_runs WHERE status = 'failed'", "DATABASE_URL is incomplete"},
		"platform bad address": {nil, func(l *lab) { l.Config.DatabaseURL = "mysql://u:not-the-password@h:x/x" }, "SELECT error FROM platform_backup_runs WHERE status = 'failed'", "DATABASE_URL is incomplete"},
		"platform certificate": {nil, func(l *lab) { l.Config.DatabaseURL = platformURL + "?ssl_ca=/nowhere/ca.pem" }, "SELECT error FROM platform_backup_runs WHERE status = 'failed'", "the platform database CA certificate can't be read"},
		"not MySQL":            {nil, func(l *lab) { l.Config.DatabaseURL = "postgresql://a@b/c" }, "SELECT COUNT(*) FROM platform_backup_runs", "1"},
		"platform never ends":  {[]string{"INSERT INTO platform_backup_runs (`trigger`, status, created_at, started_at, job_name) VALUES ('manual', 'running', '2031-03-04 03:22:00', '2031-03-04 03:22:00', 'pbk-9')"}, func(l *lab) { l.fake.all = &end{State: "running"} }, "SELECT error FROM platform_backup_runs WHERE status = 'failed'", tooLong},
		"old tools":            {[]string{never, add("db", "export", ", source_run_id, export_key", ", "+dbRun+", 'exports/1/1.sql.gz'")}, func(l *lab) { l.fake.all = failed("Repository is not configured") }, lastError, "The backup tooling on the platform is older than this download needs. An administrator has to update it; try again later."},
		"weekly":               {[]string{"UPDATE app_backup_config SET schedule = 'weekly' WHERE app_id = 1"}, nil, "SELECT next_backup_at > '2031-03-11 00:00:00' FROM app_backup_config WHERE app_id = 1", ""},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			l, now := backedUp(t)
			l.fake.all = nil
			for _, q := range x.before {
				l.exec(l.sql(q))
			}
			if x.do != nil {
				x.do(l)
			}
			due(t.Context(), l, now)
			if what == "weekly" {
				if got := l.one(x.q); got != "1" && got != "true" {
					t.Error(got)
				}
				return
			}
			l.is(x.q, x.want)
		})
	}
}

func TestSmallParts(t *testing.T) {
	t.Parallel()
	for ref, want := range map[string][2]string{"": {}, "nginx": {"nginx", "latest"}, "a:5/b": {"a:5/b", "latest"}, "a:5/b:1@sha256:0": {"a:5/b", "1"}} {
		if name, version := splitImage(ref); want != [2]string{name, version} {
			t.Errorf("%q: %q, %q", ref, name, version)
		}
	}
	if megabytes(5<<20) != "5 MB" || megabytes(3<<30/2) != "1.5 GB" {
		t.Error(megabytes(5<<20), megabytes(3<<30/2))
	}
	l, now := backedUp(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte("a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	l.Config.DatabaseURL += "?ssl_ca=" + ca
	if env, err := l.platformDatabase(); err != nil || env["DB_CA"] != "a certificate" || env["DB_PORT"] != "3306" {
		t.Error(env, err)
	}
	l.Config.Work.Backups = false
	if _, err := l.Sweep(t.Context(), now); err != nil {
		t.Error(err)
	}
	l.calls = nil
	if err := l.Tick(t.Context(), now); err != nil || l.calls != nil {
		t.Error("backups are off:", l.calls, err)
	}
	if err := final(t.Context(), l, now, true); err != nil {
		t.Error(err)
	}
	empty := &store.BackupSet{}
	if Status(empty, nil) != "deleted" || Status(empty, []*store.BackupRun{{Status: "queued"}}) != "running" || Status(empty, []*store.BackupRun{{Status: "failed"}, {Status: "succeeded"}}) != "partial" {
		t.Error("the state of a backup is wrong")
	}
}

// A volume is measured by a small job beside its app when no backup does it.
func TestMeasure(t *testing.T) {
	t.Parallel()
	l, now := backedUp(t)
	ctx := t.Context()
	l.exec("UPDATE app_backup_config SET schedule = 'off'")
	const at, used = "SELECT volume_stat_job FROM apps WHERE id = 1", "SELECT volume_used_bytes FROM apps WHERE id = 1"
	tick := func(after time.Duration) {
		t.Helper()
		if err := l.Tick(ctx, now.Add(after)); err != nil {
			t.Fatal(err)
		}
	}
	every := l.options().MeasureEvery
	l.fake.all = nil
	tick(every)
	l.is(at, "vs-1")
	l.Broken = []string{"status"}
	tick(every + time.Minute)
	l.Broken, l.fake.all = nil, &end{State: "running"}
	tick(every + 2*time.Minute)
	l.is(at, "vs-1")
	l.fake.all = &end{"succeeded", []string{`PICOPAAS_RESULT {"used_bytes": 77}`}}
	tick(every + 3*time.Minute)
	l.is(at, "")
	l.is(used, "77")
	l.Broken = []string{"start"}
	tick(2*every + 4*time.Minute)
	l.is(at, "")
	l.Broken = nil
	l.exec("UPDATE apps SET status = 'suspended'")
	tick(4 * every)
	l.is(at, "") // its pod is gone, and with it the place to run the job
	l.Config.Work.VolumeBackups = false
	tick(6 * every)
	l.is(at, "")
}

// Whatever the cluster and the bucket refuse, a sweep does the rest and says what it couldn't do.
func TestSweepTroubles(t *testing.T) {
	t.Parallel()
	l, now := backedUp(t)
	ctx := t.Context()
	l.exec("UPDATE backup_runs SET status = 'running', started_at = '2031-03-01 00:00:00' WHERE kind = 'db'")
	l.Broken = []string{"status", "orphans", "exports", "uploads", "repositories"}
	s, err := l.Sweep(ctx, now)
	if err != nil || len(s.Errors) != sweptErrors || !strings.HasPrefix(s.Errors[0], "run ") {
		t.Fatalf("%+v, %v", s, err)
	}
	l.is(going, "1")
	l.Broken = nil
	for i := range int64(40) {
		l.fake.step.Repositories = append(l.fake.step.Repositories, i+1<<30)
	}
	l.Old = []string{"exports/1/1.sql.gz"}
	l.exec(l.sql("INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at, started_at) VALUES (1, 'db', 'manual', 'running', '2031-03-01 00:00:00', '2031-03-01 00:00:00')")) // without a job
	l.exec(l.sql("INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at) VALUES (1, 'bucket', 'manual', 'queued', '2031-03-01 00:00:00')"))
	l.exec(l.sql("INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at, export_key) VALUES (1, 'db', 'export', 'succeeded', '2031-03-04 03:00:00', 'exports/1/1.sql.gz')"))
	l.fake.all = good("eeeeeeee")
	if s, err = l.Sweep(ctx, now); err != nil || len(s.Errors) != 0 || s.Cleaned["runs_finished"] != 1 || s.Cleaned["runs_failed"] != 1 || s.Cleaned["queued_failed"] != 1 || s.Cleaned["exports"] != 1 || len(s.Orphans) != sweptRepos {
		t.Fatalf("%+v, %v", s, err)
	}
	if got := l.one("SELECT value FROM platform_settings WHERE value LIKE '%last_run_at%'"); len(got) > sweptMost || !strings.Contains(got, "runs_failed") {
		t.Error(got)
	}
	l.is("SELECT COUNT(*) FROM audit_log WHERE action = 'backup.export_deleted'", "1")
}

func (l *lab) tick(now time.Time, jobs *end) {
	l.t.Helper()
	l.fake.all = jobs
	if err := l.Tick(context.Background(), now); err != nil {
		l.t.Fatal(err)
	}
}

// When the newest backup of a part is deleted, the settings must tell about the one before it, and the retention rules' report
// must mark the backups that can't be restored anymore.
func TestNewestDeleted(t *testing.T) {
	t.Parallel()
	l, now := backedUp(t)
	next := now.Add(day)
	l.tick(next, nil)
	long := "bbbbbbbb" + strings.Repeat("0", 56)
	l.tick(next.Add(time.Minute), &end{"succeeded", []string{"PICOPAAS_FORGOTTEN aaaaaaaa" + strings.Repeat("0", 56) + " short " + long, `PICOPAAS_RESULT {"snapshot_id":"BBBBBBBB","bytes_added":2.5,"repo_bytes":300}`}})
	l.is("SELECT COUNT(*) FROM backup_runs WHERE snapshot_expired_at IS NOT NULL AND snapshot_id = 'aaaaaaaa'", "3")
	l.tick(next.Add(2*time.Minute), good(""))
	last := l.number(lastGood)
	if _, _, err := l.Delete(t.Context(), 1, last, store.At(next.Add(3*time.Minute))); err != nil {
		t.Fatal(err)
	}
	l.is("SELECT COUNT(*) FROM backup_runs WHERE status = 'deleting'", "1")
	l.tick(next.Add(4*time.Minute), nil)
	l.tick(next.Add(5*time.Minute), good(""))
	l.is("SELECT status FROM backup_runs WHERE id = "+fmt.Sprint(last), "deleted")
	l.is("SELECT COUNT(*) FROM app_backup_config WHERE db_last_backup_at = (SELECT MIN(finished_at) FROM backup_runs WHERE kind = 'db')", "1")
	l.is("SELECT db_last_bytes FROM app_backup_config WHERE app_id = 1", "10")
	l.is("SELECT db_repo_bytes FROM app_backup_config WHERE app_id = 1", "100") // as the deletion reported
	l.is("SELECT last_status FROM app_backup_config WHERE app_id = 1", "succeeded")
}

// Two jobs must not use one database server or one repository at the same time, and two whole downloads have no room.
func TestWaiting(t *testing.T) {
	t.Parallel()
	l, now := backedUp(t)
	l.exec("UPDATE app_backup_config SET schedule = 'off'")
	l.exec("UPDATE app_databases SET db_server_id = 1")
	l.exec(l.sql("INSERT INTO backup_sets (id, app_id, `trigger`, created_at) VALUES (70, 2, 'manual', '2031-03-04 03:22:00')"))
	add := func(app int, kind, trigger, more string) {
		l.exec(l.sql(fmt.Sprintf("INSERT INTO backup_runs (app_id, kind, `trigger`, status, created_at, export_key, set_id) VALUES (%d, '%s', '%s', 'queued', '2031-03-04 03:22:00', %s)", app, kind, trigger, more)))
	}
	add(1, "db", "manual", "NULL, NULL")
	add(2, "db", "manual", "NULL, 70")
	add(1, "db", "prune", "NULL, NULL")
	add(1, "package", "export", "'exports/1/8.tar.gz', 1")
	add(1, "package", "export", "'exports/1/9.tar.gz', 1")
	state := func(want string) {
		t.Helper()
		var got []string
		for i := range int64(5) {
			got = append(got, l.one(fmt.Sprintf("SELECT status FROM backup_runs WHERE id = (SELECT MAX(id) FROM backup_runs) - %d", 4-i))[:1])
		}
		if s := strings.Join(got, ""); s != want {
			t.Errorf("%s, not %s", s, want)
		}
	}
	l.tick(now, nil)
	state("rqqrq")
	l.tick(now.Add(time.Minute), &end{State: "running"})
	state("rqqrq")
	l.tick(now.Add(2*time.Minute), good("cccccccc"))
	state("srqsr") // the clean-up waits for the server as well
	l.Config.Work.Backup.AtOnce = 1
	add(1, "bucket", "manual", "NULL, NULL")
	l.tick(now.Add(3*time.Minute), &end{State: "running"})
	l.is(going, "2")
	l.is(queued, "2")
}
