package backup

import (
	"context"
	"fmt"
	"time"

	"github.com/seaburr/picopaas/server/internal/manifests"
	"github.com/seaburr/picopaas/server/internal/store"
)

const measuredAtOnce = 2 // volumes for each tick

// measure finds out how full apps' volumes are. Nothing in the cluster tells the platform, so a tiny job beside the app looks.
func (e *Engine) measure(ctx context.Context, now store.Time) error {
	o := e.options()
	going, err := store.Measurements(ctx, e.DB)
	if err != nil {
		return err
	}
	for _, m := range going {
		ns := manifests.Name(m.AppID)
		s, err := e.Runner.Status(ctx, ns, m.Job)
		if err != nil {
			logged("asking for a measurement", err, "app", m.AppID)
			continue
		}
		if s.State == "running" && !(m.Started.Valid && now.Sub(m.Started.Time) > o.MeasureDeadline+time.Minute) {
			continue
		}
		if used := amount(s.Result, "used_bytes"); used.Valid {
			if err := store.VolumeUse(ctx, e.DB, m.AppID, used.Int64, now); err != nil {
				return err
			}
		}
		if err := store.Measured(ctx, e.DB, m.AppID); err != nil {
			return err
		}
		logged("removing a measurement", e.Runner.Cleanup(ctx, ns, m.Job), "app", m.AppID)
	}
	if !e.Config.Work.VolumeBackups {
		return nil
	}
	due, err := store.Apps(ctx, e.DB, "volume_size_gi > 0 AND volume_phase = 'Bound' AND status = 'running' AND volume_stat_job IS NULL "+
		"AND (volume_stat_at IS NULL OR volume_stat_at <= ?) AND id NOT IN (SELECT app_id FROM backup_runs WHERE kind = 'volume' AND "+isActive+") "+
		"ORDER BY CASE WHEN volume_stat_at IS NULL THEN 0 ELSE 1 END, volume_stat_at, id", plus(now, -o.MeasureEvery))
	if err != nil {
		return err
	}
	started := 0
	for _, a := range due {
		if started >= measuredAtOnce {
			break
		}
		v, err := e.volume(ctx, a)
		if err != nil { // volumes are off
			continue
		}
		p := &v.BackupPod // it needs next to nothing, and must not need more than the app may have
		p.CPUM, p.MemMi, p.EphemeralMi = min(50, p.CPUM), min(32, p.MemMi), min(16, p.EphemeralMi)
		p.CPURequestM, p.MemRequestMi, p.EphemeralRequestMi = min(10, p.CPURequestM), min(16, p.MemRequestMi), min(8, p.EphemeralRequestMi)
		j := &Job{Name: fmt.Sprintf("vs-%d", a.ID), Namespace: manifests.Name(a.ID), Env: vars{"MODE": "stat", "KIND": "volume"}, Volume: v, Deadline: o.MeasureDeadline}
		err = e.Runner.Cleanup(ctx, j.Namespace, j.Name) // of one that was left behind: they all have the same name
		if err == nil {
			err = e.Runner.Start(ctx, j)
		}
		if err != nil {
			logged("measuring a volume", err, "app", a.ID)
			j.Name = "" // tried again when the next one is due
		} else {
			started++
		}
		if err := store.Measuring(ctx, e.DB, a.ID, j.Name, now); err != nil {
			return err
		}
	}
	return nil
}
