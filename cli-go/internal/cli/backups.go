package cli

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/cli/internal/py"
)

func (c *cli) backups(a app) obj {
	b := c.obj("GET", a.path("/backups"), nil)
	if !b.has("feature_enabled") {
		fail("Backups aren't enabled on this platform.")
	}
	return b
}

func succeeded(o obj) bool { return o.is("status", "succeeded") }
func expired(o obj) bool   { return succeeded(o) && o.has("snapshot_expired_at") }

func backupList(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	b := c.backups(a)
	schedule := "off (scheduled backups are opt-in: picopaas backup enable " + a.name() + ")"
	if b.has("enabled") {
		schedule = b.str("schedule")
	}
	c.print("%s: scheduled backups %s; state %s", a.name(), schedule, b.str("state"))
	if b.has("last_success_at") {
		c.print("last success: %s", ago(b.str("last_success_at")))
	}
	if b.has("enabled") && b.has("next_backup_at") {
		c.print("next backup: %s", b.str("next_backup_at"))
	}
	if v := b.obj("volume_backups"); v.has("note") {
		c.print("volume: not backed up. %s", v.str("note"))
	}
	sets, runs := b.list("backups"), b.list("runs")
	if b.opt("backups") == nil { // an older server: only the flat list of runs
		c.printRuns(a, runs)
		return 0
	}
	if len(sets) == 0 {
		c.print("No backups yet. Run one with: picopaas backup run %s", a.name())
		c.printRestores(runs)
		return 0
	}
	c.print("%6s  %-10s %-10s %-22s %9s  WHEN", "ID", "HOW", "STATUS", "PARTS", "SIZE")
	var restorable []string
	gone := false
	for _, set := range sets {
		var parts, errors []string
		for _, p := range asList(set.need("parts")) {
			kind := p.str("kind")
			switch {
			case expired(p):
				gone = true
				parts = append(parts, kind+" (expired)")
			case succeeded(p):
				parts = append(parts, kind)
				if kind == "db" || kind == "bucket" {
					restorable = append(restorable, fmt.Sprintf("%s %s (backup %s)", p.str("run_id"), kind, set.str("id")))
				}
			default:
				parts = append(parts, kind+" ("+p.str("status")+")")
			}
			if p.has("error") {
				errors = append(errors, kind+": "+p.str("error"))
			}
		}
		size := "0.0"
		if set.has("size_bytes") {
			size = set.mb("size_bytes")
		}
		c.print("%6s  %-10s %-10s %-22s %6s MB  %s", set.str("id"), set.str("trigger"), set.str("status"),
			strings.Join(parts, ","), size, ago(set.str("created_at")))
		for _, e := range errors {
			c.print("        %s", e)
		}
	}
	name := py.ShellQuote(a.name())
	c.print("Download one with: picopaas backup download %s [ID]", name)
	c.printRestores(runs)
	if restorable != nil {
		c.print("Restorable parts (run id, kind, backup): %s", strings.Join(restorable, "; "))
		c.print("Restore one with: picopaas backup restore %s RUN_ID", name)
	}
	if gone {
		c.print("(expired) = retention removed that backup's snapshot, so it can't be restored.")
	}
	return 0
}

func inParens(o obj, key string) string {
	if !o.has(key) {
		return ""
	}
	return "  (" + o.str(key) + ")"
}

// printRestores lists the restores, which belong to no backup.
func (c *cli) printRestores(runs []obj) {
	title := false
	for _, r := range runs {
		if r.opt("trigger") != "restore" {
			continue
		}
		if !title {
			c.print("Restores:")
			title = true
		}
		from := ""
		if r.has("source_run_id") {
			from = " from run " + r.str("source_run_id")
		}
		c.print("%6s  restore %-7s%s  %s  %s%s", r.str("id"), r.str("kind"), from, word(r.str("status")), ago(r.str("created_at")), inParens(r, "error"))
	}
}

func (c *cli) printRuns(a app, runs []obj) {
	if len(runs) == 0 {
		c.print("No backups yet. Run one with: picopaas backup run %s", a.name())
		return
	}
	c.print("%6s  %-8s %-10s %-10s %9s  WHEN", "RUN", "KIND", "HOW", "STATUS", "SIZE")
	for _, r := range runs {
		size, status := "-", r.str("status")
		if r.opt("bytes_added") != nil {
			size = r.mb("bytes_added") + " MB"
		}
		if expired(r) {
			status = "expired"
		}
		c.print("%6s  %-8s %-10s %-10s %9s  %s%s", r.str("id"), r.str("kind"), r.str("trigger"), status, size, ago(r.str("created_at")), inParens(r, "error"))
	}
}

func backupRestore(c *cli, args args) int {
	a, run := c.findApp(args.str("name")), string(args.int("run_id"))
	c.print("Restoring backup run %s into %s:\n"+
		"  1. A safety backup of the current data is taken first.\n"+
		"  2. Then the backup replaces the app's current database or blob storage.\n"+
		"  3. If the safety backup fails, nothing changes.", run, a.name())
	confirm, given := args["confirm"].(string)
	if !given {
		if !c.isTerminal(c.in) {
			fail("Not a terminal: pass --confirm %s to confirm the restore.", a.name())
		}
		fmt.Fprintf(c.prompts(), "Type the app's name (%s) to confirm: ", a.name())
		line, err := bufio.NewReader(c.in).ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			fail("No name was typed; nothing was restored.")
		}
		confirm = strings.TrimSpace(line)
	}
	if confirm != a.name() {
		fail("The name doesn't match the app's name; nothing was restored.")
	}
	r := c.obj("POST", a.path("/backups/"+run+"/restore"), body("confirm", confirm))
	c.print("Restore queued as run %s (safety backup: run %s); it starts once the safety backup succeeds.\n"+
		"Follow it with: picopaas backup list %s", r.str("id"), py.Str(r.opt("safety_run_id")), py.ShellQuote(a.name()))
	return 0
}

func backupRun(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	var kinds []string
	set := ""
	for _, r := range asList(c.json("POST", a.path("/backups"), nil)) {
		kinds = append(kinds, r.str("kind"))
		if set == "" && r.has("set_id") {
			set = " " + r.str("set_id")
		}
	}
	c.print("Backup%s queued for %s (%s); it starts within a minute. Check it with: picopaas backup list %s",
		set, a.name(), strings.Join(kinds, ", "), py.ShellQuote(a.name()))
	return 0
}

func backupEnable(c *cli, args args) int {
	a, on := c.findApp(args.str("name")), args.str("backup_cmd") == "enable"
	b := c.obj("PATCH", a.path("/backups"), body("enabled", on))
	if on {
		c.print("Scheduled backups are on for %s (%s). The first one starts within a minute or two.", a.name(), b.str("schedule"))
	} else {
		c.print("Scheduled backups are off for %s. You can still run one with: picopaas backup run %s", a.name(), py.ShellQuote(a.name()))
	}
	return 0
}

// fetch waits until the platform has prepared an export, then saves it. It returns the size in MB and the path.
func (c *cli) fetch(a app, start, output, fallback string) (size, path string) {
	export := a.path("/backups/exports/" + c.obj("POST", start, nil).str("export_id"))
	deadline := time.Now().Add(c.exportWait)
	shown := ""
	for {
		e := c.obj("GET", export, nil)
		status := e.str("status")
		switch status {
		case "ready":
			path = cmp.Or(output, baseName(e.or("filename", "")), fallback)
			return c.download(e.str("url"), path, "The storage service refused the download (%d). Run the command again."), path
		case "failed", "expired":
			why := "."
			if e.has("error") {
				why = ": " + e.str("error")
			}
			fail("Preparing the download %s%s Try again.", status, why)
		}
		if status != shown {
			c.note("Preparing the download (%s)...", status)
			shown = status
		}
		if time.Now().After(deadline) {
			fail("The download is taking too long to prepare. Try again in a few minutes.")
		}
		c.sleepFor(c.poll)
	}
}

func backupDownload(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	b := c.backups(a)
	name, id := py.ShellQuote(a.name()), args.int("set_id")
	if run := args.int("run_id"); run != "" {
		if id != "" {
			fail("Pass either a backup ID or --run, not both.")
		}
		c.downloadRun(a, b, run, args.str("output"))
		return 0
	}
	usable := func(set obj) bool { return succeeded(set) || set.is("status", "partial") }
	sets := b.list("backups") // newest first
	i := slices.IndexFunc(sets, func(set obj) bool {
		if id != "" {
			return set.need("id") == any(id)
		}
		return usable(set)
	})
	switch {
	case id != "" && (i < 0 || !usable(sets[i])):
		fail("Backup %s is not a finished backup of %s. See: picopaas backup list %s", id, a.name(), name)
	case i < 0:
		fail("%s has no successful backup yet. Run one with: picopaas backup run %s", a.name(), name)
	}
	set := sets[i]
	if set.is("status", "partial") {
		var bad []string
		for _, p := range asList(set.need("parts")) {
			if !succeeded(p) {
				bad = append(bad, p.str("kind"))
			}
		}
		c.note("Note: backup %s is partial (%s failed); the package holds the parts that succeeded.", set.str("id"), strings.Join(bad, ", "))
	}
	size, path := c.fetch(a, a.path("/backups/sets/"+set.str("id")+"/download"), args.str("output"), "backup-"+set.str("id")+".tar.gz")
	c.print("Downloaded backup %s (%s MB) to %s.", set.str("id"), size, path)
	return 0
}

func (c *cli) downloadRun(a app, b obj, id py.Int, output string) {
	for _, r := range b.list("runs") {
		kind := r.str("kind")
		if r.need("id") != any(id) || !succeeded(r) || r.is("trigger", "restore") || kind != "db" && kind != "bucket" && kind != "volume" {
			continue
		}
		size, path := c.fetch(a, a.path("/backups/"+string(id)+"/download"), output, "backup-"+string(id))
		c.print("Downloaded %s backup %s (%s MB) to %s.", kind, id, size, path)
		return
	}
	fail("Run %s is not a successful backup part of %s. See: picopaas backup list %s", id, a.name(), py.ShellQuote(a.name()))
}

// prompts is where a question goes: to the error stream if both ends are a terminal, as Python's input() does.
func (c *cli) prompts() io.Writer {
	if f, ok := c.out.(*os.File); ok && c.isTerminal(f) {
		return c.err
	}
	return c.out
}
