package advisor

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/store"
)

// Load finds out what the rules need about some apps, with a few queries however many apps there are.
func Load(ctx context.Context, q store.Q, limits *resources.Rules, apps []*store.App, now time.Time) ([]*Facts, error) {
	cfg := limits.Config
	ctx = limits.Settings.Hold(ctx)
	window := time.Duration(cfg.MetricPoints) * cfg.Work.SampleEvery
	out, by, ids := make([]*Facts, len(apps)), map[int64]*Facts{}, make([]int64, len(apps))
	for i, a := range apps {
		most := limits.Ceilings(ctx, a)
		out[i] = &Facts{App: a, Now: now, Limits: limits.Effective(ctx, a), Ceilings: most, Floors: resources.Floors(a, most), Window: window, WatchEvery: cfg.Work.ImageWatchEvery}
		by[a.ID], ids[i] = out[i], a.ID
	}
	in, args := store.In(ids)
	at := store.At(now)
	databases, err1 := store.Databases(ctx, q, "d.app_id IN "+in, args...)
	buckets, err2 := store.Buckets(ctx, q, "app_id IN "+in, args...)
	versions, err3 := store.VersionsOf(ctx, q, ids)
	configs, err4 := store.BackupsWhere(ctx, q, "c.app_id IN "+in, args...)
	events, err5 := store.EventsSince(ctx, q, ids, at.Ago(diskWithin))
	samples, err6 := store.SamplesOf(ctx, q, ids, at.Ago(window))
	if err := errors.Join(err1, err2, err3, err4, err5, err6); err != nil {
		return nil, err
	}
	for _, d := range databases {
		by[d.AppID].Database = &Data{Size: d.Size, Quota: by[d.AppID].Limits.DBQuotaMB * mib, Over: d.Over, CreatedAt: d.CreatedAt.Time}
	}
	for _, b := range buckets {
		by[b.AppID].Bucket = &Data{Size: b.Size, Quota: by[b.AppID].Limits.StorageQuotaMB * mib, Over: b.Over, CreatedAt: b.CreatedAt.Time}
	}
	for _, v := range versions { // the newest first
		switch f := by[v.AppID]; {
		case v.Digest == f.App.Digest.String:
			if !f.Since.Valid {
				f.Since = v.CreatedAt
			}
		case f.Previous == "":
			f.Previous = v.Digest
		}
	}
	for _, b := range configs {
		by[b.AppID].Backups = b
	}
	for _, e := range events {
		by[e.App].Events = append(by[e.App].Events, &e.Event)
	}
	for _, s := range samples {
		by[s.App].Samples = append(by[s.App].Samples, sampleOf(s))
	}
	for _, f := range out {
		f.Samples = settled(f.Samples)
	}
	return out, nil
}

// sampleOf finds the busiest pod. Samples from before each pod was noted only have the sum, so the average has to do.
func sampleOf(s *store.AppSample) Sample {
	out := Sample{At: s.At.Time}
	var pods map[string][]float64
	if s.PerPod.String != "" && json.Unmarshal([]byte(s.PerPod.String), &pods) != nil {
		pods = nil
	}
	for name, use := range pods {
		if len(use) < 2 {
			out.CPUM, out.MemMi, out.Pods = 0, 0, nil
			break
		}
		out.CPUM, out.MemMi, out.Pods = max(out.CPUM, int64(use[0])), max(out.MemMi, int64(use[1])), append(out.Pods, name)
	}
	if out.Pods == nil {
		n := max(1, s.Pods)
		out.CPUM, out.MemMi = (s.CPUM+n-1)/n, (s.MemMi+n-1)/n
	}
	return out
}
