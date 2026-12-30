package cli

import (
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/cli/internal/py"
)

// userCommand is the command after "--".
func userCommand(args args) []string {
	argv := args.list("cmd")
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if len(argv) == 0 {
		fail("Give a command after --, for example: picopaas run myapp -- python manage.py migrate")
	}
	return argv
}

// output prints the lines of a run or job, or the server's note if there are none.
func (c *cli) output(r obj) {
	lines := r.strs("lines")
	for _, l := range lines {
		c.print("%s", l)
	}
	if len(lines) == 0 && r.has("note") {
		c.note("note: %s", r.str("note"))
	}
}

// run starts a command in the app's environment, waits for it and returns its exit code.
func run(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	req := body("command", userCommand(args))
	if t := args.int("timeout"); t != "" && t != "0" {
		req = append(req, py.Field{K: "timeout_seconds", V: t})
	}
	r := c.obj("POST", a.path("/runs"), req)
	id := r.str("id")
	c.note("Started run %s on %s (stops after %ss).", id, a.name(), r.str("timeout_seconds"))
	deadline := time.Now().Add(time.Duration(number(r.need("timeout_seconds"))*float64(time.Second)) + c.runGrace)
	for r.is("status", "pending") || r.is("status", "running") {
		if time.Now().After(deadline) {
			fail("The run is taking too long to report back. Check it with: picopaas logs %s or GET %s.", a.name(), a.path("/runs/"+id))
		}
		c.sleepFor(c.poll)
		r = c.obj("GET", a.path("/runs/"+id), nil)
	}
	out := c.obj("GET", a.path("/runs/"+r.str("id")+"/logs?tail=1000"), nil)
	if out.has("truncated") {
		c.note("(output shortened: showing the last lines)")
	}
	c.output(out)
	if r.is("status", "succeeded") {
		return 0
	}
	why := ""
	if r.has("reason") {
		why = " (" + r.str("reason") + ")"
	}
	c.note("The run %s%s.", word(r.str("status")), why)
	if code, err := strconv.Atoi(py.Str(r.opt("exit_code"))); err == nil && code > 0 && code < 256 {
		return code
	}
	return 1
}

func (c *cli) findJob(a app, name string) obj {
	for _, j := range c.list("GET", a.path("/jobs")) {
		if j.is("name", name) {
			return j
		}
	}
	fail("%s has no scheduled job named %s. List them with: picopaas cron ls %s", a.name(), name, a.name())
	return nil
}

func cronList(c *cli, args args) int {
	jobs := c.list("GET", c.findApp(args.str("name")).path("/jobs"))
	if len(jobs) == 0 {
		c.print("No scheduled jobs.")
	}
	for _, j := range jobs {
		seen := "not run yet"
		if j.has("last_run") {
			seen = "last: " + j.obj("last_run").str("status")
		}
		c.print("%-20s %-18s %-9s %-16s %s", j.str("name"), j.str("schedule"), j.str("state"), seen, strings.Join(j.strs("command"), " "))
	}
	return 0
}

func cronAdd(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	j := c.obj("POST", a.path("/jobs"), body("name", args.str("job"), "schedule", args.str("schedule"), "command", userCommand(args)))
	c.print("Added job %s (%s UTC) to %s.", j.str("name"), j.str("schedule"), a.name())
	return 0
}

func cronRemove(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	j := c.findJob(a, args.str("job"))
	c.send("DELETE", a.path("/jobs/"+j.str("id")), nil)
	c.print("Removed job %s from %s.", j.str("name"), a.name())
	return 0
}

func cronLogs(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	j := c.findJob(a, args.str("job"))
	c.output(c.obj("GET", a.path("/jobs/"+j.str("id")+"/logs?tail="+string(args.int("tail"))), nil))
	return 0
}
