package cli

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/seaburr/picopaas/cli/internal/argparse"
	"github.com/seaburr/picopaas/cli/internal/py"
)

func buildPath(b obj, rest string) string { return "/kaisen/builds/" + b.str("id") + rest }

// findBuild is a build with its details, by numeric id or by name or slug.
func (c *cli) findBuild(ref string) obj {
	if ref != "" && strings.Trim(ref, "0123456789") == "" {
		if id, ok := argparse.ParseInt(ref); ok {
			return c.obj("GET", "/kaisen/builds/"+string(id), nil)
		}
	}
	find := func(match func(obj) bool) (hits []obj) {
		for _, b := range c.list("GET", c.inProject("/kaisen/builds")) {
			if match(b) {
				hits = append(hits, b)
			}
		}
		return hits
	}
	hits := find(func(b obj) bool { return b.is("name", ref) || b.is("slug", ref) })
	if hits == nil {
		hits = find(func(b obj) bool { return strings.EqualFold(b.str("name"), ref) })
	}
	switch len(hits) {
	case 0:
		fail("No build named %s. Run `picopaas kaisen ls` to see your builds.", ref)
	case 1:
	default:
		ids := make([]string, len(hits))
		for i, b := range hits {
			ids[i] = b.str("id") + " (" + b.str("name") + ")"
		}
		fail("More than one build matches %s: %s. Use the numeric id, or pick a project with --project <slug>.", ref, strings.Join(ids, ", "))
	}
	return c.obj("GET", buildPath(hits[0], ""), nil)
}

func byID(x, y obj) int { return cmp.Compare(number(x.need("id")), number(y.need("id"))) }

func openQuestions(b obj) []obj {
	var open []obj
	for _, i := range b.list("inbox") {
		if i.opt("kind") == "question" && i.opt("status") == "open" {
			open = append(open, i)
		}
	}
	slices.SortStableFunc(open, byID)
	return open
}

// activeRun is the newest run that hasn't ended, or nil.
func activeRun(b obj) obj {
	var live []obj
	for _, r := range b.list("runs") {
		if s := r.opt("status"); s == "queued" || s == "running" || s == "waiting" {
			live = append(live, r)
		}
	}
	if live == nil {
		return nil
	}
	return slices.MaxFunc(live, byID)
}

func cost(b obj) string {
	v, ok := py.Obj(b).Get("cost_usd")
	if !ok {
		return "$0.00"
	}
	return fmt.Sprintf("$%.2f", number(v))
}

func (c *cli) printBuild(b obj) {
	c.print("build:  %s (id %s)", b.str("name"), b.str("id"))
	c.print("status: %s", word(b.str("status")))
	if b.has("app") {
		a := b.obj("app")
		c.print("app:    https://%s (%s)", a.str("hostname"), word(a.str("status")))
	} else {
		c.print("app:    not deployed")
	}
	c.print("cost:   %s", cost(b))
	if b.has("last_error") {
		c.print("error:  %s", b.str("last_error"))
	}
	questions := openQuestions(b)
	if len(questions) == 0 {
		return
	}
	pick := ""
	if len(questions) > 1 {
		pick = ", --item ID to pick one"
	}
	c.print("open questions (answer with `picopaas kaisen answer <build> <text>`%s):", pick)
	for _, q := range questions {
		c.print("  [%s] %s", q.str("id"), q.str("text"))
	}
}

func kaisenList(c *cli, _ args) int {
	builds := c.list("GET", c.inProject("/kaisen/builds"))
	if len(builds) == 0 {
		c.print("No builds yet. Create one with: picopaas kaisen new NAME --brief-file brief.md")
		return 0
	}
	rows := [][]string{{"ID", "NAME", "STATUS", "APP", "COST", "QUESTIONS"}}
	for _, b := range builds {
		app, questions := "-", "0"
		if b.has("app_hostname") {
			app = "https://" + b.str("app_hostname")
		}
		if v, ok := py.Obj(b).Get("open_questions"); ok {
			questions = py.Str(v)
		}
		rows = append(rows, []string{b.str("id"), b.str("name"), word(b.str("status")), app, cost(b), questions})
	}
	c.table(rows)
	return 0
}

func kaisenNew(c *cli, args args) int {
	path := args.str("brief_file")
	read := func() (string, error) { return readText(c.in) }
	if path != "-" {
		read = func() (string, error) { return readTextFile(path) }
	}
	brief, err := read()
	if err != nil {
		fail("Can't read the brief file %s: %s.", path, capital(reason(err)))
	}
	req := body("name", args.str("name"), "brief", brief, "start", !args.on("no_start"))
	if c.project != "" {
		req = append(req, py.Field{K: "project_id", V: c.findProject(c.project).need("id")})
	}
	if args["plan_first"] != nil {
		req = append(req, py.Field{K: "plan_first", V: args.on("plan_first")})
	}
	b := c.obj("POST", "/kaisen/builds", req)
	c.print("Created build %s (id %s), status %s.", b.str("name"), b.str("id"), word(b.str("status")))
	if b.has("start_error") {
		fail("%s", b.str("start_error"))
	}
	if args.on("no_start") {
		c.print("Not started. Start it with: picopaas kaisen resume %s", b.str("id"))
	}
	return 0
}

// signature changes when a watch has something new to say.
func signature(b obj) string {
	run, state := activeRun(b), []string{b.str("status")}
	for _, q := range openQuestions(b) {
		state = append(state, q.str("id"))
	}
	return fmt.Sprintf("%q", append(state, py.Repr(run.opt("step")), py.Repr(run.opt("last_tool")), py.Repr(b.obj("app").opt("status"))))
}

// watchCode is the exit code for a build that finished or needs the user, or -1 if it's still going.
func watchCode(b obj) int {
	switch status := b.str("status"); {
	case len(openQuestions(b)) > 0 || status == "waiting":
		return 2
	case status == "done":
		return 0
	case status == "stopped" || status == "error" || status == "idle":
		return 1
	}
	return -1
}

func kaisenStatus(c *cli, args args) int {
	b := c.findBuild(args.str("build"))
	c.printBuild(b)
	if !args.on("watch") {
		return 0
	}
	defer c.catchInterrupt()()
	last, changed := signature(b), false
	for watchCode(b) < 0 {
		var next obj
		if c.sleepFor(c.kaisenPoll) {
			next = c.obj("GET", buildPath(b, ""), nil)
		}
		if c.ctx.Err() != nil {
			c.note("Stopped watching. The build keeps going; check it with `picopaas kaisen status`.")
			return 130
		}
		b = next
		now := signature(b)
		if now == last {
			continue
		}
		last, changed = now, true
		extra := ""
		if run := activeRun(b); run.has("step") {
			extra = " (step " + run.str("step")
			if run.has("last_tool") {
				extra += ", " + run.str("last_tool")
			}
			extra += ")"
		}
		c.print("status: %s%s", word(b.str("status")), extra)
	}
	if changed || !b.is("status", "done") {
		c.printBuild(b)
	}
	return watchCode(b)
}

func kaisenAnswer(c *cli, args args) int {
	b := c.findBuild(args.str("build"))
	name, open := b.str("name"), openQuestions(b)
	if len(open) == 0 {
		fail("Build %s has no open question to answer.", name)
	}
	q := open[0]
	if item := args.int("item"); item != "" {
		i := slices.IndexFunc(open, func(q obj) bool { return q.need("id") == any(item) })
		if i < 0 {
			ids := make([]string, len(open))
			for n, q := range open {
				ids[n] = q.str("id")
			}
			fail("Question %s is not open on build %s. Open: %s.", item, name, strings.Join(ids, ", "))
		}
		q = open[i]
	} else if len(open) > 1 {
		listed := make([]string, len(open))
		for i, q := range open {
			text := []rune(q.str("text"))
			listed[i] = "[" + q.str("id") + "] " + string(text[:min(60, len(text))])
		}
		fail("Build %s has %d open questions (%s). Pick one with --item ID.", name, len(open), strings.Join(listed, "; "))
	}
	c.send("POST", buildPath(b, "/inbox/"+q.str("id")+"/answer"), body("text", args.str("text")))
	c.print("Answered question %s on build %s.", q.str("id"), name)
	return 0
}

func kaisenChange(c *cli, args args) int {
	b := c.findBuild(args.str("build"))
	r := c.obj("POST", buildPath(b, "/feedback"), body("text", args.str("text")))
	c.print("Change requested on build %s; status %s.", r.str("name"), word(r.str("status")))
	return 0
}

func kaisenDeploy(c *cli, args args) int {
	b := c.findBuild(args.str("build"))
	c.send("POST", buildPath(b, "/deploy"), nil)
	c.print("Deploying build %s. Follow it with: picopaas kaisen status %s", b.str("name"), b.str("id"))
	return 0
}

func kaisenStop(c *cli, args args) int {
	b := c.findBuild(args.str("build"))
	run := activeRun(b)
	if run == nil {
		fail("Build %s has no active run to stop (status %s).", b.str("name"), word(b.str("status")))
	}
	if !run.is("status", "waiting") {
		fail("Run %s is %s, and the API only stops a run that is waiting on a question "+
			"(there is no route to stop a queued or running one). Let it finish, or answer/stop it once it asks.", run.str("id"), run.str("status"))
	}
	c.send("POST", buildPath(b, "/runs/"+run.str("id")+"/stop"), nil)
	c.print("Stopped run %s on build %s. Continue later with: picopaas kaisen resume %s", run.str("id"), b.str("name"), b.str("id"))
	return 0
}

func kaisenResume(c *cli, args args) int {
	b := c.findBuild(args.str("build"))
	r := c.obj("POST", buildPath(b, "/run"), nil)
	c.print("Started a run on build %s; status %s.", r.str("name"), word(r.str("status")))
	return 0
}
