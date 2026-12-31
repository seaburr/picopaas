// Package advisor tells an app's owner what is wrong with it or soon will be, and what helps. Port of app/advisor.py.
//
// A rule is a function of what is known about one app. It never changes anything: an action only describes a call that the web
// UI can make after the user confirms it. At a limit that the owner can't raise there is no action, and the text says what the
// owner can do instead.
package advisor

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
	"github.com/seaburr/picopaas/server/internal/resources"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	day = 24 * time.Hour
	mib = 1 << 20

	youngest = time.Hour        // a younger app gets no advice
	settling = 10 * time.Minute // samples this soon after a pod appeared show its start, not how it runs
	hot      = 90               // percent of the limit that counts as being at it
	hotInRow = 5                // samples
	hotShare = 10               // percent of all samples that is enough for the CPU

	oomWithin, oomCritical  = day, 3
	loopWithin, loopCrashes = 10 * time.Minute, 3
	loopRecent              = 30 * time.Minute // since the last crash of a loop
	flapWithin, flapCrashes = day, 3
	diskWithin              = 7 * day
	updateBlamed            = 30 * time.Minute // a crash this soon after an update points at it
	quotaWarns, quotaCrit   = 80, 95           // percent
	volumeWarns, volumeCrit = 80, 90
	unusedFor               = 7 * day
	unwatchedFor            = day
	stuckFor                = 7 * day
	overdue                 = 2    // times the interval of the backups
	raise                   = 1.25 // times the limit is what a suggested one is
)

// Facts are what the rules know about one app.
type Facts struct {
	App                      *store.App
	Now                      time.Time
	Limits, Ceilings, Floors resources.Limits // of each pod: what it has, the most its owner can choose, and the least
	Database, Bucket         *Data            // nil = it has none
	Events                   []*store.Event   // the oldest first
	Samples                  []Sample         // the oldest first
	Since                    store.Time       // when the running version was first seen to work
	Previous                 string           // the digest of the one before it
	Backups                  *store.Backups
	Window, WatchEvery       time.Duration // how far back samples go; how often tags are looked up
}

// Data is what an app stores in one place.
type Data struct {
	Size, Quota int64 // bytes
	Over        bool
	CreatedAt   time.Time
}

// Sample is what the busiest pod used at a time.
type Sample struct {
	At          time.Time
	CPUM, MemMi int64
	Pods        []string
}

// Finding is one piece of advice.
type Finding struct {
	Rule, Severity, Title, Evidence string
	Action                          pyjson.Obj // nil = there is none
}

// JSON is the API's form of it.
func (f *Finding) JSON() pyjson.Obj {
	var action any
	if f.Action != nil {
		action = f.Action
	}
	return pyjson.Obj{{K: "rule", V: f.Rule}, {K: "severity", V: f.Severity}, {K: "title", V: f.Title}, {K: "evidence", V: f.Evidence}, {K: "action", V: action}}
}

// Rank orders severities, the worst first.
func (f *Finding) Rank() int {
	return slices.Index([]string{"critical", "warning", "info"}, f.Severity)
}

// Link is an action that only opens a page.
func Link(label, to string) pyjson.Obj {
	return pyjson.Obj{{K: "kind", V: "link"}, {K: "label", V: label}, {K: "to", V: to}}
}

func (f *Facts) link(label, more string) pyjson.Obj {
	return Link(label, fmt.Sprintf("/apps/%d%s", f.App.ID, more))
}

func (f *Facts) logs() pyjson.Obj { return f.link("Open logs", "#logs") }

// --- words ---

func duration(d time.Duration) string {
	s := int64(d / time.Second)
	switch {
	case s%86400 == 0 && s > 86400:
		return fmt.Sprintf("%d d", s/86400)
	case s%3600 == 0 && s >= 3600:
		return fmt.Sprintf("%d h", s/3600)
	case s >= 3600:
		return fmt.Sprintf("%.1f h", float64(s)/3600)
	}
	return fmt.Sprintf("%d min", max(1, int(math.RoundToEven(float64(s)/60))))
}

func (f *Facts) ago(t time.Time) string { return duration(max(0, f.Now.Sub(t))) }

func clock(t time.Time) string { return t.UTC().Format("15:04 UTC") }

func megabytes(n int64) string { return fmt.Sprintf("%.1f", float64(n)/mib) }

func percent(part, whole int64) int { return int(math.RoundToEven(float64(part*100) / float64(whole))) }

func times(n int) string {
	if n == 1 {
		return "1 time"
	}
	return fmt.Sprintf("%d times", n)
}

func short(digest string) string { return store.Cut(strings.TrimPrefix(digest, "sha256:"), 12) }

var exitCode = regexp.MustCompile(`exited with code (\d+)`)

func code(e *store.Event) string {
	if m := exitCode.FindStringSubmatch(e.Message); m != nil {
		return ", exit code " + m[1]
	}
	return ""
}

// --- limits ---

// limit is one that an owner can change.
type limit struct {
	key, noun, unit string
	step            int64
	of              func(*resources.Limits) int64
	reduce          string // what helps when it can't be raised
	restarts        bool
}

var (
	cpu     = limit{"cpu_limit_m", "CPU", "m", 50, func(l *resources.Limits) int64 { return l.CPULimitM }, "CPU use", true}
	memory  = limit{"mem_limit_mi", "memory", "MB", 32, func(l *resources.Limits) int64 { return l.MemLimitMi }, "memory use", true}
	scratch = limit{"ephemeral_limit_mi", "scratch disk", "MB", 32, func(l *resources.Limits) int64 { return l.EphemeralMi }, "scratch file use", true}
	bucket  = limit{"storage_quota_mb", "bucket quota", "MB", 1, func(l *resources.Limits) int64 { return l.StorageQuotaMB }, "", false}
)

// raised is the action that raises a limit, or nil if it can't be. Then more says what helps instead.
func (f *Facts) raised(l limit) (action pyjson.Obj, more string) {
	now, most := l.of(&f.Limits), l.of(&f.Ceilings)
	to := max(l.of(&f.Floors), min(most, int64(math.Ceil(float64(now)*raise/float64(l.step)))*l.step))
	if now >= most || to <= now {
		return nil, fmt.Sprintf("At the platform cap (%d %s). Reduce %s.", most, l.unit, l.reduce)
	}
	return pyjson.Obj{{K: "kind", V: "set_resource"}, {K: "label", V: fmt.Sprintf("Raise %s to %d %s", l.noun, to, l.unit)}, {K: "field", V: l.key}, {K: "from", V: now},
		{K: "to", V: to}, {K: "unit", V: l.unit}, {K: "restarts_app", V: l.restarts}}, ""
}

// --- what happened ---

func (f *Facts) events(kind string, within time.Duration) (out []*store.Event) {
	for _, e := range f.Events {
		if e.Kind == kind && !e.At.Before(f.Now.Add(-within)) {
			out = append(out, e)
		}
	}
	return out
}

// atLimit counts the samples in which a pod is at its limit: all of them, and the longest row.
func (f *Facts) atLimit(of func(Sample) int64, limit int64) (all, row int) {
	n := 0
	for _, s := range f.Samples {
		if n++; of(s)*100 < hot*limit {
			n = 0
			continue
		}
		all, row = all+1, max(row, n)
	}
	return all, row
}

func cpuOf(s Sample) int64    { return s.CPUM }
func memoryOf(s Sample) int64 { return s.MemMi }

func (f *Facts) peak() int64 {
	return slices.MaxFunc(f.Samples, func(a, b Sample) int { return int(a.MemMi - b.MemMi) }).MemMi
}

// settled leaves out samples from while a pod was starting. The pods of the oldest sample may have run for any time.
func settled(all []Sample) (out []Sample) {
	seen := map[string]time.Time{}
	for i, s := range all {
		starting := false
		for _, p := range s.Pods {
			at, known := seen[p]
			if !known {
				if at = s.At; i == 0 {
					at = time.Time{}
				}
				seen[p] = at
			}
			starting = starting || s.At.Sub(at) < settling
		}
		if !starting {
			out = append(out, s)
		}
	}
	return out
}

// --- the rules ---

type rule struct {
	id, title string
	check     func(*Facts) *Finding // what it returns gets the id, and the title if it has none
	admin     bool                  // only administrators see it
}

var rules = []rule{
	{"mem.oom", "Out of memory", outOfMemory, false},
	{"mem.near_limit", "Memory near its limit", nearMemory, false},
	{"cpu.saturated", "CPU pinned at its limit", busy, false},
	{"restart.loop", "Restart loop", looping, false},
	{"restart.flapping", "App keeps exiting", flapping, false},
	{"disk.scratch", "Scratch disk full", scratchFull, false},
	{"db.near_quota", "Database near quota", databaseFull, false},
	{"bucket.near_quota", "Bucket near quota", bucketFull, false},
	{"volume.near_full", "Volume near full", volumeFull, false},
	{"addon.unused", "", unused, false},
	{"image.mutable_tag", "Mutable image tag", movingTag, false},
	{"image.rejected", "Newest image rejected", rejected, false},
	{"health.none", "No HTTP health check", unwatched, false},
	{"health.failing", "Health check failing", unhealthy, false},
	{"backup.failing", "Backup failing", backups, false},
	{"app.stuck_error", "Stuck in error", stuck, true},
}

// covers says which finding there is no need for next to another one.
var covers = map[string]string{"mem.oom": "mem.near_limit", "restart.loop": "restart.flapping"}

// Findings is the advice about an app, the worst first. One that is meant to be off, or is very young, gets none.
func (f *Facts) Findings(admin bool) (out []*Finding) {
	if a := f.App; a.Status == "suspended" || a.Status == "sleeping" || f.Now.Sub(a.CreatedAt.Time) < youngest {
		return nil
	}
	covered := map[string]bool{}
	for _, r := range rules {
		if r.admin && !admin || covered[r.id] {
			continue
		}
		if x := r.check(f); x != nil {
			if x.Rule = r.id; x.Title == "" {
				x.Title = r.title
			}
			covered[covers[r.id]] = true
			out = append(out, x)
		}
	}
	slices.SortStableFunc(out, func(a, b *Finding) int { return a.Rank() - b.Rank() })
	return out
}

func outOfMemory(f *Facts) *Finding {
	all := f.events("oom", oomWithin)
	if len(all) == 0 {
		return nil
	}
	x := &Finding{Severity: "warning"}
	if len(all) >= oomCritical {
		x.Severity = "critical"
	}
	peak, more := "", ""
	if len(f.Samples) > 0 {
		peak = fmt.Sprintf(", peak %d MB in the last %s", f.peak(), duration(f.Window))
	}
	x.Action, more = f.raised(memory)
	x.Evidence = strings.TrimSpace(fmt.Sprintf("OOM-killed %s in %s (last %s). Memory limit %d MB%s. %s", times(len(all)), duration(oomWithin), clock(all[len(all)-1].At.Time),
		f.Limits.MemLimitMi, peak, more))
	return x
}

func nearMemory(f *Facts) *Finding {
	_, row := f.atLimit(memoryOf, f.Limits.MemLimitMi)
	if row < hotInRow {
		return nil
	}
	action, more := f.raised(memory)
	return &Finding{Severity: "warning", Action: action, Evidence: strings.TrimSpace(fmt.Sprintf("Memory at or above %d%% of its %d MB limit for %d samples in a row "+
		"(peak %d MB, last %s). The app is likely to be OOM-killed. %s", hot, f.Limits.MemLimitMi, row, f.peak(), duration(f.Window), more))}
}

func busy(f *Facts) *Finding {
	n := len(f.Samples)
	all, row := f.atLimit(cpuOf, f.Limits.CPULimitM)
	if n < hotInRow || row < hotInRow && all*100 < hotShare*n {
		return nil
	}
	action, more := f.raised(cpu)
	return &Finding{Severity: "warning", Action: action, Evidence: strings.TrimSpace(fmt.Sprintf("CPU at or above %d%% of its %d m limit in %d of %d samples (last %s), "+
		"longest run %d samples. Pinned at its CPU limit. %s", hot, f.Limits.CPULimitM, all, n, duration(f.Window), row, more))}
}

func looping(f *Facts) *Finding {
	all, stated := f.events("crashed", flapWithin), f.App.Reason.String == "crash_loop"
	burst := false
	for i := range max(0, len(all)-loopCrashes+1) {
		first, last := all[i].At, all[i+loopCrashes-1].At
		burst = burst || last.Sub(first.Time) <= loopWithin && !last.Before(f.Now.Add(-loopRecent))
	}
	if !burst && !stated {
		return nil
	}
	x := &Finding{Severity: "critical", Evidence: "Status is crash_loop: the container starts and exits repeatedly.", Action: f.logs()}
	if n := len(all); n > 0 {
		es, status := "es", "restarting repeatedly"
		if n == 1 {
			es = ""
		}
		if stated {
			status = "crash_loop"
		}
		x.Evidence = fmt.Sprintf("%d crash%s in %s (last %s%s); status is %s.", n, es, duration(flapWithin), clock(all[n-1].At.Time), code(all[n-1]), status)
	}
	if !f.Since.Valid || f.Previous == "" || f.App.Digest.String == "" {
		return x
	}
	i := slices.IndexFunc(all, func(e *store.Event) bool { return !e.At.Before(f.Since.Time) })
	if i >= 0 && all[i].At.Sub(f.Since.Time) <= updateBlamed {
		x.Evidence += fmt.Sprintf(" Started after the image update %s -> %s (%s ago).", short(f.Previous), short(f.App.Digest.String), f.ago(f.Since.Time))
		x.Action = pyjson.Obj{{K: "kind", V: "rollback"}, {K: "label", V: "Roll back to " + short(f.Previous)}, {K: "digest", V: f.Previous}, {K: "restarts_app", V: true}}
	}
	return x
}

func flapping(f *Facts) *Finding {
	all := f.events("crashed", flapWithin)
	if len(all) < flapCrashes {
		return nil
	}
	last := all[len(all)-1]
	return &Finding{Severity: "warning", Action: f.logs(), Evidence: fmt.Sprintf("Exited %s in %s (last %s%s).", times(len(all)), duration(flapWithin), clock(last.At.Time), code(last))}
}

func scratchFull(f *Facts) *Finding {
	all := f.events("disk", diskWithin)
	if len(all) == 0 {
		return nil
	}
	action, more := f.raised(scratch)
	return &Finding{Severity: "warning", Action: action, Evidence: strings.TrimSpace(fmt.Sprintf("Scratch disk limit (%d MB) exceeded %s in %s (last %s); the app was evicted. "+
		"Scratch files are lost on restart; write persistent files to the bucket or a volume. %s", f.Limits.EphemeralMi, times(len(all)), duration(diskWithin),
		clock(all[len(all)-1].At.Time), more))}
}

// fullness is how bad a size is, "" when it is fine.
func (d *Data) fullness(warns, crit int64) string {
	switch {
	case d.Quota <= 0:
		return ""
	case d.Over || d.Size*100 >= crit*d.Quota:
		return "critical"
	case d.Size*100 >= warns*d.Quota:
		return "warning"
	}
	return ""
}

func (d *Data) holds(what string) string {
	return fmt.Sprintf("%s holds %s of %d MB (%d%%).", what, megabytes(d.Size), d.Quota/mib, percent(d.Size, d.Quota))
}

// nearQuota is a finding about a database or a bucket.
func (d *Data) nearQuota(what string) *Finding {
	if d == nil {
		return nil
	}
	x := &Finding{Severity: d.fullness(quotaWarns, quotaCrit)}
	if x.Severity == "" {
		return nil
	}
	if x.Evidence = d.holds(what); d.Over {
		x.Title = what + " over its quota"
	}
	return x
}

func databaseFull(f *Facts) *Finding {
	x := f.Database.nearQuota("Database")
	if x != nil {
		x.Evidence += " Delete data to get under the quota."
	}
	return x
}

func bucketFull(f *Facts) *Finding {
	x := f.Bucket.nearQuota("Bucket")
	if x == nil {
		return nil
	}
	if x.Action, _ = f.raised(bucket); x.Action == nil {
		x.Evidence += " Delete objects to get under the quota."
	}
	return x
}

func volumeFull(f *Facts) *Finding {
	d := &Data{Size: f.App.VolumeUsed.Int64, Quota: f.App.VolumeGi.Int64 << 30}
	severity := d.fullness(volumeWarns, volumeCrit)
	if severity == "" {
		return nil
	}
	return &Finding{Severity: severity, Evidence: d.holds("Volume") + " Delete files from the volume."}
}

// unused leaves volumes out, because nobody knows when they were added.
func unused(f *Facts) *Finding {
	var names, says []string
	for _, x := range []struct {
		name string
		*Data
	}{{"Database", f.Database}, {"Bucket", f.Bucket}} {
		if x.Data != nil && x.Size == 0 && f.Now.Sub(x.CreatedAt) >= unusedFor {
			names, says = append(names, x.name), append(says, fmt.Sprintf("%s attached %s ago, still empty (0 MB).", x.name, f.ago(x.CreatedAt)))
		}
	}
	if names == nil {
		return nil
	}
	return &Finding{Severity: "info", Title: strings.Join(names, " and ") + " unused", Evidence: strings.Join(says, " ")}
}

// movesWithLatest reports whether an image is named by the tag latest, which is also what no tag means.
func movesWithLatest(image string) bool {
	if strings.Contains(image, "@") {
		return false
	}
	tag := image[strings.LastIndexByte(image, '/')+1:]
	i := strings.LastIndexByte(tag, ':')
	return i < 0 || tag[i+1:] == "latest"
}

func movingTag(f *Facts) *Finding {
	if !f.App.AutoUpdate || !movesWithLatest(f.App.Image) {
		return nil
	}
	return &Finding{Severity: "info", Action: f.link("Open settings", "/edit"), Evidence: fmt.Sprintf("Image %s uses the tag latest, which moves. A push redeploys the app within %d min. "+
		"A version tag controls when updates ship.", f.App.Image, f.WatchEvery/time.Minute)}
}

func rejected(f *Facts) *Finding {
	var says []string
	if d := f.App.Rejected.String; d != "" {
		says = append(says, fmt.Sprintf("Image %s failed to start; the previous version is running.", short(d)))
	}
	if e := f.App.UpdateError.String; e != "" && !f.App.UpdateErrorDismissed {
		says = append(says, "Last image update: "+e)
	}
	if says == nil {
		return nil
	}
	return &Finding{Severity: "warning", Evidence: strings.Join(says, " "), Action: f.link("Open versions", "#h-versions")}
}

func unwatched(f *Facts) *Finding {
	if f.App.HealthCheck || f.App.Status != "running" || f.Now.Sub(f.App.CreatedAt.Time) < unwatchedFor {
		return nil
	}
	return &Finding{Severity: "info", Action: f.link("Open settings", "/edit"), Evidence: fmt.Sprintf("Only a TCP check on port %d runs. A hung process that still accepts connections is not "+
		"restarted. An HTTP health check restarts it.", f.App.Port)}
}

func unhealthy(f *Facts) *Finding {
	why := f.App.Reason.String
	if f.App.Status != "error" || why != "not_ready" && why != "timeout" {
		return nil
	}
	what := fmt.Sprintf("TCP check on port %d is not succeeding", f.App.Port)
	if f.App.HealthCheck {
		what = fmt.Sprintf("Health check on %s is not returning 2xx/3xx", f.App.HealthPath)
	}
	return &Finding{Severity: "critical", Evidence: fmt.Sprintf("Status error (%s): %s.", why, what), Action: f.logs()}
}

func backups(f *Facts) *Finding {
	b := f.Backups
	days := map[string]int{"daily": 1, "weekly": 7}
	if b == nil || !b.Enabled || b.Locked || days[b.Schedule] == 0 {
		return nil
	}
	since, last := b.CreatedAt, "No good backup yet."
	if b.Succeeded.Valid {
		since, last = b.Succeeded, "Last good backup "+f.ago(b.Succeeded.Time)+" ago."
	}
	x := &Finding{Severity: "warning", Action: f.link("Open backups", "#h-backups")}
	for _, p := range []struct {
		of     string
		status string
		err    string
	}{{"Files", b.Status.String, b.Error.String}, {"Database", b.Database.Status.String, b.Database.Error.String},
		{"Volume", b.Volume.Status.String, b.Volume.Error.String}, {"Bucket", b.Bucket.Status.String, b.Bucket.Error.String}} {
		if p.status != "failed" {
			continue
		}
		if p.err != "" {
			p.err = ": " + p.err
		}
		x.Evidence = fmt.Sprintf("%s backup failed%s. %s", p.of, p.err, last)
		return x
	}
	if f.Now.Sub(since.Time) <= time.Duration(days[b.Schedule]*overdue)*day {
		return nil
	}
	x.Title, x.Evidence = "Backups overdue", fmt.Sprintf("%s The %s schedule expects one every %d d.", last, b.Schedule, days[b.Schedule])
	return x
}

func stuck(f *Facts) *Finding {
	age, known := f.App.FailingFor(f.Now)
	if !known || age < stuckFor {
		return nil
	}
	why := f.App.Reason.String
	if why == "" {
		why = "unknown"
	}
	return &Finding{Severity: "info", Evidence: fmt.Sprintf("In error for at least %s (%s).", duration(age.Truncate(day)), why)}
}
