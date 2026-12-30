package cli

import (
	"github.com/seaburr/picopaas/cli/internal/argparse"
)

const defaultURL = "https://platform.picopaas.xyz"

type command func(*cli, args) int

// newParser describes the whole command line. Help and error texts follow from it.
func newParser() *argparse.Parser {
	type action = argparse.Action
	const name = "the app's name"
	project := action{Flags: []string{"--project"}, Unset: true, Metavar: "SLUG", Help: "work inside this project (slug, name or id)"}
	output := func(help string) action { return action{Flags: []string{"-o", "--output"}, Help: help} }

	p := argparse.New("picopaas", "Deploy and manage PicoPaaS apps.")
	p.Epilog = "environment:\n" +
		"  PICOPAAS_TOKEN  your pp_sk_ API key (create one at <PICOPAAS_URL>/keys)\n" +
		"  PICOPAAS_URL    PicoPaaS address (default " + defaultURL + ")"
	p.Add(action{Flags: []string{"-v", "--verbose"}, Kind: argparse.True, Help: "show HTTP status codes in error messages"})
	p.Add(action{Flags: []string{"--project"}, Metavar: "SLUG",
		Help: "work inside this project (slug, name or id; default env PICOPAAS_PROJECT; apply defaults to your personal project)"})
	p.Commands("command")
	// Commands that take an app start with its name.
	forApp := func(parent *argparse.Parser, cmd, help string, run command) *argparse.Parser {
		sub := parent.Command(cmd, help, run)
		sub.Add(action{Dest: "name", Help: name})
		return sub
	}

	ap := p.Command("apply", "create or update an app from a YAML spec", command(apply))
	ap.Add(action{Flags: []string{"-f", "--file"}, Required: true, Help: "path to the YAML spec"})
	ap.Add(action{Flags: []string{"--secret"}, Kind: argparse.Append, Default: []string{}, Metavar: "NAME=value",
		Help: "supply a secret declared in the spec (repeatable)"})
	p.Command("apps", "list your apps (all projects, or one with --project)", command(apps))
	p.Command("projects", "list your projects with their slugs, roles and app usage", command(projects))
	forApp(p, "status", "show an app's state, URL and, if it failed, why", status)
	forApp(p, "rotate", "rotate an app's database or storage credentials", rotate).Exclusive(true,
		action{Flags: []string{"--db"}, Kind: argparse.True, Help: "rotate the database password"},
		action{Flags: []string{"--storage"}, Kind: argparse.True, Help: "rotate the storage bucket keys"})
	forApp(p, "storage-delete", "delete objects from an app's storage bucket (frees an over-cap bucket)", storageDelete).Exclusive(true,
		action{Flags: []string{"--prefix"}, Help: "delete only objects whose key starts with this"},
		action{Flags: []string{"--all"}, Kind: argparse.True, Help: "delete every object in the bucket"})
	st := p.Command("storage", "upload to or download from an app's storage bucket", nil)
	st.Commands("storage_command")
	up := forApp(st, "upload", "upload a local file (streamed; limited by the bucket's remaining quota)", storageUpload)
	up.Add(action{Dest: "file", Help: "local file to upload"})
	up.Add(action{Flags: []string{"--key"}, Help: "object key (default: the file's name)"})
	dl := forApp(st, "download", "download one object", storageDownload)
	dl.Add(action{Dest: "key", Help: "object key"})
	dl.Add(output("local file (default: the key's last segment)"))

	cmd := action{Dest: "cmd", Nargs: argparse.Command, Help: "-- followed by the command and its arguments"}
	rn := forApp(p, "run", "run a command once in an app's environment and print its output (picopaas run APP -- CMD...)", run)
	rn.Add(action{Flags: []string{"--timeout"}, Int: true, Metavar: "SECONDS",
		Help: "stop the command after this long (default and maximum set by the platform)"})
	rn.Add(cmd)
	cr := p.Command("cron", "scheduled jobs of an app (schedules are UTC)", nil)
	cr.Commands("cron_command")
	forApp(cr, "ls", "list an app's scheduled jobs", cronList)
	ca := forApp(cr, "add", `add a job: picopaas cron add APP JOB "*/15 * * * *" -- CMD...`, cronAdd)
	ca.Add(action{Dest: "job", Help: "job name (lowercase letters, digits, hyphens)"})
	ca.Add(action{Dest: "schedule", Help: `five-field cron schedule in quotes, for example "0 3 * * *"`})
	ca.Add(project)
	ca.Add(cmd)
	forApp(cr, "rm", "remove a scheduled job", cronRemove).Add(action{Dest: "job", Help: "job name"})
	cg := forApp(cr, "logs", "print the output of a job's latest run", cronLogs)
	cg.Add(action{Dest: "job", Help: "job name"})
	cg.Add(action{Flags: []string{"--tail"}, Int: true, Default: argparse.Int("200"), Help: "lines (1 to 1000, default 200)"})
	lg := forApp(p, "logs", "print an app's recent logs", logs)
	lg.Add(action{Flags: []string{"--tail"}, Int: true, Default: argparse.Int("200"), Help: "lines per pod (1 to 1000, default 200)"})
	lg.Add(action{Flags: []string{"--pod"}, Help: "only this pod (see the note printed when an app has several)"})

	forApp(p, "restart", "restart an app, pulling the latest image for its tag", restart)
	forApp(p, "check-image", "re-check the image tag now and roll out a new image if there is one", checkImage)
	forApp(p, "sleep", "scale an app to zero pods; its database, storage and domains stay", sleep)
	forApp(p, "wake", "wake a sleeping app", wake)
	forApp(p, "events", "show recent restart events (out of memory, crash, disk)", events)
	forApp(p, "versions", "list the app's recent image versions", versions)
	forApp(p, "usage", "show database and storage usage", usage)
	forApp(p, "export", "print an app as a YAML spec (secret values are not exported)", export).
		Add(output("write to this file instead of stdout"))
	forApp(p, "delete", "permanently delete an app and its data", deleteApp).
		Add(action{Flags: []string{"--yes"}, Kind: argparse.True, Help: "confirm the deletion"})
	forApp(p, "rollback", "redeploy an earlier image version (see `versions`)", rollback).
		Add(action{Dest: "digest", Help: "the version's digest, from `picopaas versions`"})
	forApp(p, "domain", "show, set, verify or remove an app's custom domain", domain).Exclusive(false,
		action{Flags: []string{"--set"}, Dest: "host", Metavar: "HOST", Help: "attach this domain and print the DNS records to add"},
		action{Flags: []string{"--verify"}, Kind: argparse.True, Help: "check the DNS records and activate the domain"},
		action{Flags: []string{"--remove"}, Kind: argparse.True, Help: "detach the custom domain"})

	bk := p.Command("backup", "list, run, enable, download or restore an app's backups", nil)
	bk.Commands("backup_cmd")
	forApp(bk, "list", "show backup settings and recent backups", backupList)
	forApp(bk, "run", "start a backup now (one per app per hour)", backupRun)
	forApp(bk, "enable", "turn on scheduled (daily) backups", backupEnable)
	forApp(bk, "disable", "turn off scheduled backups (manual backups still work)", backupEnable)
	re := forApp(bk, "restore", "restore a database or blob storage backup run into the app (replaces its data)", backupRestore)
	re.Add(action{Dest: "run_id", Int: true, Help: "a succeeded db or bucket run id (see `backup list`)"})
	re.Add(action{Flags: []string{"--confirm"}, Metavar: "APP_NAME", Help: "the app's name, instead of typing it (for scripts)"})
	bd := forApp(bk, "download", "download a backup as one .tar.gz package (default: the newest finished backup)", backupDownload)
	bd.Add(action{Dest: "set_id", Nargs: argparse.Optional, Int: true, Help: "a backup ID from `backup list` (default: the newest finished one)"})
	bd.Add(action{Flags: []string{"--run"}, Dest: "run_id", Int: true, Metavar: "RUN_ID", Help: "download one part (a single run) instead of the whole package"})
	bd.Add(output("local file (default: the name the platform suggests)"))
	forApp(p, "wiring", "show what an app is wired to: domains, database, storage, volume, backups, other apps", wiring).
		Add(action{Flags: []string{"--json"}, Kind: argparse.True, Help: "print the raw API response"})

	ka := p.Command("kaisen", "drive Kaisen builds (Preview): list, create, watch, answer, change, deploy, stop, resume", nil)
	ka.Commands("kaisen_command")
	kaisen := func(cmd, help string, run command) *argparse.Parser {
		sub := ka.Command(cmd, help, run)
		sub.Add(project)
		if cmd != "ls" && cmd != "new" {
			sub.Add(action{Dest: "build", Help: "build id, name or slug"})
		}
		return sub
	}
	kaisen("ls", "list your builds", kaisenList)
	kn := kaisen("new", "create a build from a brief and start it", kaisenNew)
	kn.Add(action{Dest: "name", Help: "the build's name"})
	kn.Add(action{Flags: []string{"--brief-file"}, Required: true, Metavar: "PATH", Help: "file holding the brief, or - for stdin"})
	kn.Add(action{Flags: []string{"--plan-first"}, Kind: argparse.OnOff,
		Help: "ask Kaisen to confirm its plan before building (default: the project setting)"})
	kn.Add(action{Flags: []string{"--no-start"}, Kind: argparse.True,
		Help: "create the build without starting it (start later with `kaisen resume`)"})
	ks := kaisen("status", "show a build's status, app, cost, last error and open questions", kaisenStatus)
	ks.Description = "Show a build's status, app URL and state, cost, last error and open questions."
	ks.Epilog = "with --watch, poll until the build finishes or needs you. Exit codes:\n" +
		"  0  done (build finished; the app is deployed if it was set to deploy)\n" +
		"  1  failed, stopped, or never started (idle)\n" +
		"  2  waiting on an open question (see `kaisen answer`)\n" +
		"  130  interrupted with Ctrl-C (the build keeps running)\n" +
		"Without --watch the exit code is 0 whatever the status."
	ks.Add(action{Flags: []string{"--watch"}, Kind: argparse.True, Help: "poll every few seconds, print changes, exit 0/1/2 as below"})
	kw := kaisen("answer", "answer the build's open question", kaisenAnswer)
	kw.Add(action{Dest: "text", Help: "your answer"})
	kw.Add(action{Flags: []string{"--item"}, Int: true, Metavar: "ID", Help: "the question's inbox id (needed when several are open)"})
	kaisen("change", "ask for a change to a finished build", kaisenChange).Add(action{Dest: "text", Help: "what to change"})
	kaisen("deploy", "deploy the build's files to its app", kaisenDeploy)
	kaisen("stop", "stop a run that is waiting on a question", kaisenStop)
	kaisen("resume", "start, or resume a stopped or failed build", kaisenResume)

	ad := p.Command("admin", "platform administrator commands", nil)
	ad.Commands("admin_command")
	ab := ad.Command("backup", "backup helpers", nil)
	ab.Commands("backup_command")
	rs := ab.Command("restore", "restore a database or blob storage backup into an app (replaces its data)", command(adminRestore))
	rs.Add(action{Dest: "run_id", Int: true, Help: "the backup run's id (GET /apps/ID/backups lists them)"})
	rs.Add(action{Flags: []string{"--to"}, Required: true, Metavar: "APP",
		Help: "target app (name or id); never the source unless --overwrite-source"})
	rs.Add(action{Flags: []string{"--overwrite-source"}, Kind: argparse.True,
		Help: "allow restoring over the source app (it must be suspended)"})

	for _, sub := range p.Subs() { // also accept `picopaas apps --project x`
		sub.Add(project)
	}
	return p
}
