package kaisen

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/kube"
	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/store"
)

// The logs of previews. The worker can't reach the cluster, so the reconciler writes the end of a log to the database for as long
// as somebody works on the build. Port of app/kaisen/logs.py.

const (
	logLines = 100
	logLine  = 400 // characters
	logBytes = 8192
)

// PodLogs reads the logs of an app.
type PodLogs interface {
	PodLogs(ctx context.Context, namespace string, tail int, pod string) (*kube.Logs, error)
}

// KeepLogs writes down the end of the log of every preview whose build is worked on, or whose tests still run, and forgets the
// others. platformKeys are hidden too.
func KeepLogs(ctx context.Context, db *store.DB, box *fernet.Box, cluster PodLogs, platformKeys []string, now time.Time) error {
	type row struct{ app, build int64 }
	rows, err := store.List(ctx, db, func(r *row) []any { return []any{&r.app, &r.build} },
		"SELECT a.id, b.id FROM apps a JOIN kaisen_builds b ON b.id = a.kaisen_build_id WHERE a.deleted_at IS NULL AND a.status IN ('deploying', 'running', 'error') AND b.deleted_at IS NULL "+
			"AND (b.status IN ('queued', 'running', 'waiting') OR (b.test_status IN ('pending', 'running') AND b.test_ran_at > ?)) ORDER BY a.id", store.At(now.Add(-watchTests)))
	if err != nil {
		return err
	}
	old, err := store.List(ctx, db, func(id *int64) []any { return []any{id} }, "SELECT app_id FROM kaisen_preview_logs")
	if err != nil {
		return err
	}
	for _, id := range old {
		if !slices.ContainsFunc(rows, func(r *row) bool { return r.app == *id }) {
			if _, err := db.ExecContext(ctx, "DELETE FROM kaisen_preview_logs WHERE app_id = ?", *id); err != nil {
				return err
			}
		}
	}
	for _, r := range rows {
		log, no := cluster.PodLogs(ctx, manifests.Name(r.app), logLines, "")
		if no != nil {
			continue // there is no pod yet, or the cluster is busy; what is there already stays
		}
		err = errors.Join(err, keepLog(ctx, db, box, r.app, r.build, log, platformKeys, now))
	}
	return err
}

func keepLog(ctx context.Context, db *store.DB, box *fernet.Box, app, build int64, log *kube.Logs, platformKeys []string, now time.Time) error {
	b, err := BuildByID(ctx, db, build)
	if err != nil || b == nil {
		return err
	}
	a, err := store.FindApp(ctx, db, "id = ?", app)
	if err != nil || a == nil {
		return err
	}
	p, err := store.LiveProject(ctx, db, b.ProjectID)
	if err != nil || p == nil {
		return err
	}
	set, err := LoadSettings(ctx, db, box, p)
	if err != nil {
		return err
	}
	masks, err := MaskFor(ctx, db, box, set, platformKeys, b)
	if err != nil {
		return err
	}
	hide, err := cover(ctx, db, box, masks[b.ID], a)
	if err != nil {
		return err
	}
	lines := log.Lines
	if len(lines) == 0 && log.Note != "" {
		lines = []string{log.Note}
	}
	clean := make([]string, len(lines))
	for i, l := range lines { // before anything is cut: half a secret wouldn't be recognized
		clean[i] = hide.tidy(l)
	}
	text := clipLog(clean)
	return db.LockProjects(ctx, []int64{b.ProjectID}, func(tx *store.Tx) error {
		had, err := store.Count(ctx, tx, "SELECT COUNT(*) FROM kaisen_preview_logs WHERE app_id = ?", app)
		if err != nil {
			return err
		}
		if had == 0 {
			_, err = tx.ExecContext(ctx, "INSERT INTO kaisen_preview_logs (app_id, text, captured_at) VALUES (?, ?, ?)", app, text, store.At(now))
		} else {
			_, err = tx.ExecContext(ctx, "UPDATE kaisen_preview_logs SET text = ?, captured_at = ? WHERE app_id = ?", text, store.At(now), app)
		}
		if err != nil {
			return err
		}
		if b, err = BuildByID(ctx, tx, build); err != nil || b == nil || !b.Awaited(now) {
			return err
		}
		return b.RecordTests(ctx, tx, text, now)
	})
}

// clipLog is the end of a log: its last lines, none of them too long.
func clipLog(lines []string) string {
	tail := slices.Clone(lines[max(0, len(lines)-logLines):])
	for i := range tail {
		tail[i] = clip(tail[i], logLine, "")
	}
	return lastBytes(strings.Join(tail, "\n"), logBytes)
}
