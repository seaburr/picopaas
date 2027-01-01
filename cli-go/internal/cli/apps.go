package cli

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/seaburr/picopaas/cli/internal/py"
)

// findProject is a project the caller belongs to, by slug, name or id ("personal" is their personal project).
func (c *cli) findProject(ref string) obj {
	mine := c.list("GET", "/projects")
	for _, p := range mine {
		if ref == "personal" && truthy(p.need("is_personal")) || ref == p.str("slug") || ref == p.str("id") {
			return p
		}
	}
	var named []obj
	for _, p := range mine {
		if strings.EqualFold(p.str("name"), ref) {
			named = append(named, p)
		}
	}
	if len(named) != 1 {
		fail("No project %s (or its name is ambiguous). Run `picopaas projects` to see your projects and their slugs.", ref)
	}
	return named[0]
}

// inProject limits a list to --project.
func (c *cli) inProject(path string) string {
	if c.project == "" {
		return path
	}
	return path + "?project_id=" + c.findProject(c.project).str("id")
}

// app is an app from GET /apps.
type app struct{ obj }

func (a app) name() string { return a.str("name") }

// path is an API path below the app's.
func (a app) path(rest string) string { return "/apps/" + a.str("id") + rest }

func (c *cli) findApp(name string) app {
	var hits []obj
	for _, a := range c.list("GET", c.inProject("/apps")) {
		if a.is("name", name) {
			hits = append(hits, a)
		}
	}
	switch len(hits) {
	case 0:
		fail("No app named %s. Run `picopaas apps` to see your apps.", name)
	case 1:
	default:
		fail("More than one of your projects has an app named %s. Pick one with --project <slug> "+
			"(or PICOPAAS_PROJECT); `picopaas projects` lists the slugs.", name)
	}
	return app{hits[0]}
}

func parseSecrets(pairs []string) py.Obj {
	out := py.Obj{}
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			fail(`--secret needs NAME=value, for example --secret API_KEY=abc123 (got "%s").`, p)
		}
		out.Set(k, v)
	}
	return out
}

// registryLogin is the login for a private image, or nil. It comes from the environment, so that the token stays out of the
// spec file and the shell's history.
func registryLogin(user, token string) py.Obj {
	if user == "" && token == "" {
		return nil
	}
	if user == "" || token == "" {
		fail("Set both PICOPAAS_REGISTRY_USER and PICOPAAS_REGISTRY_TOKEN for a private image, or neither.")
	}
	return body("username", user, "token", token)
}

func apply(c *cli, a args) int {
	path := a.str("file")
	text, err := readTextFile(path)
	if err != nil {
		fail("Can't read %s: %s. Check the path passed to -f.", path, reason(err))
	}
	req := body("spec", text, "secrets", parseSecrets(a.list("secret")))
	if c.project != "" {
		req = append(req, py.Field{K: "project", V: c.findProject(c.project).need("slug")})
	}
	if login := registryLogin(os.Getenv("PICOPAAS_REGISTRY_USER"), os.Getenv("PICOPAAS_REGISTRY_TOKEN")); login != nil {
		req = append(req, py.Field{K: "registry_login", V: login})
	}
	r := c.obj("POST", "/apps/spec", req)
	verb, name, status, at := "Updated", r.str("name"), r.str("status"), "https://"+r.str("hostname")
	if truthy(r.need("created")) {
		verb = "Created"
	}
	switch status {
	case "error":
		c.print("%s %s, but it %s: %s", verb, name, word(status), r.or("status_detail", "no reason given"))
	case "running":
		c.print("%s %s (%s) at %s", verb, name, status, at)
	default:
		c.print("%s %s (%s). It'll be live in about a minute at %s", verb, name, word(status), at)
	}
	c.print("Check progress: picopaas status %s", name)
	return 0
}

func projects(c *cli, _ args) int {
	rows := [][]string{{"SLUG", "NAME", "ROLE", "APPS", "MEMBERS"}}
	for _, p := range c.list("GET", "/projects") {
		rows = append(rows, []string{p.str("slug"), p.str("name"), p.str("role"),
			p.str("app_count") + "/" + p.str("app_limit_effective"), p.str("member_count")})
	}
	c.table(rows)
	return 0
}

func apps(c *cli, _ args) int {
	list := c.list("GET", c.inProject("/apps"))
	if len(list) == 0 {
		c.print("No apps yet. Create one with: picopaas apply -f app.yaml")
		return 0
	}
	rows := [][]string{{"NAME", "URL", "STATUS"}}
	for _, a := range list {
		rows = append(rows, []string{a.str("name"), "https://" + a.str("hostname"), word(a.str("status"))})
	}
	c.table(rows)
	return 0
}

func status(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	line := func(label, value string) { c.print("%-9s %s", label+":", value) }
	lines := [][2]string{{"name", a.name()}, {"url", "https://" + a.str("hostname")}, {"status", word(a.str("status"))}}
	add := func(label, value string) { lines = append(lines, [2]string{label, value}) }
	if a.has("status_detail") {
		add("detail", a.str("status_detail"))
	}
	if a.has("retry_at") {
		add("retry", retryText(a.str("retry_at")))
	}
	if a.has("last_event") {
		ev := a.obj.obj("last_event")
		add("event", ago(ev.str("at"))+": "+ev.str("message"))
	}
	add("image", a.str("image"))
	health := "off"
	if a.has("health_check_enabled") {
		health = a.or("health_check_path", "off")
	}
	add("health", health)
	if a.has("replicas") && number(a.need("replicas")) > 1 {
		add("replicas", a.str("replicas"))
	}
	if a.has("volume") {
		v := a.obj.obj("volume")
		text := v.str("size_gi") + " GiB at " + v.str("mount_path")
		if v.has("phase") {
			text += " (" + v.str("phase") + ")"
		}
		add("volume", text)
	}
	if a.has("want_db") {
		engine := "MySQL"
		if a.opt("db_engine") == "pg" {
			engine = "PostgreSQL"
		}
		add("engine", engine)
	}
	quota := a.obj.obj("quota")
	for _, q := range [][3]string{{"database", "db", "delete rows or drop tables"},
		{"storage", "storage", "picopaas storage-delete " + a.name() + " --all"}} {
		if !quota.has(q[1]) {
			continue
		}
		u := quota.obj(q[1])
		text := u.mb("size_bytes") + " / " + u.mb("limit_bytes") + " MB"
		if truthy(u.need("over_quota")) {
			text += "  OVER CAP, read-only (" + q[2] + ")"
		}
		add(q[0], text)
	}
	for _, l := range lines {
		line(l[0], l[1])
	}
	return 0
}

func rotate(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	target, what := "storage", "storage bucket keys"
	if args.on("db") {
		target, what = "db", "database password"
	}
	c.send("POST", a.path("/rotate-credentials"), body("target", target))
	c.print("Rotated the %s for %s. The app is restarting.", what, a.name())
	return 0
}

func logs(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	pod := args.str("pod")
	path := a.path("/logs?tail=" + string(args.int("tail")))
	if pod != "" {
		path += "&pod=" + url.QueryEscape(pod)
	}
	r := c.obj("GET", path, nil)
	for _, line := range r.strs("lines") {
		c.print("%s", line)
	}
	if r.has("note") {
		c.note("note: %s", r.str("note"))
	}
	if pods := r.strs("pods"); len(pods) > 1 && pod == "" {
		c.note("note: %d pods; pick one with --pod (%s).", len(pods), strings.Join(pods, ", "))
	}
	return 0
}

func restart(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	c.send("POST", a.path("/restart"), nil)
	c.print("Restarting %s (pulling the latest image for its tag first).", a.name())
	c.print("Check progress: picopaas status %s", a.name())
	return 0
}

func checkImage(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	r := c.obj("POST", a.path("/check-image"), nil)
	switch {
	case r.has("image_update_error"):
		c.print("The new image was skipped, so the old one keeps running: %s", r.str("image_update_error"))
	case r.opt("status") == "pending":
		c.print("%s is rolling out a new image. Check progress: picopaas status %s", a.name(), a.name())
	default:
		c.print("%s is already on the latest image for its tag.", a.name())
	}
	return 0
}

func sleep(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	c.send("POST", a.path("/sleep"), nil)
	c.print("%s is going to sleep (its database, storage and domains stay). Wake it with: picopaas wake %s", a.name(), a.name())
	return 0
}

func wake(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	c.send("POST", a.path("/wake"), nil)
	c.print("Waking %s. Check progress: picopaas status %s", a.name(), a.name())
	return 0
}

// yamlString quotes a value for YAML, where every JSON string is also a string.
func yamlString(v any) string {
	s, ok := v.(string)
	if !ok {
		badAnswer()
	}
	return py.JSON(s)
}

// spec writes an app as a picopaas/v1 spec. Of secrets it has only the names.
func spec(a obj) string {
	var env, secrets, resources []string
	for _, e := range a.list("env") {
		if e.has("is_secret") {
			secrets = append(secrets, "  - "+e.str("key"))
		} else {
			env = append(env, "  "+e.str("key")+": "+yamlString(e.need("value")))
		}
	}
	lines := []string{"apiVersion: picopaas/v1", "name: " + yamlString(a.need("name")),
		"image: " + yamlString(a.need("image")), "port: " + a.str("port")}
	if a.has("health_check_enabled") {
		lines = append(lines, "healthCheck: { enabled: true, path: "+yamlString(a.or("health_check_path", "/healthz"))+" }")
	}
	if a.has("want_db") {
		resources = append(resources, "db: true")
		if a.opt("db_engine") == "pg" {
			resources = append(resources, "db_engine: pg")
		}
	}
	if a.has("want_storage") {
		resources = append(resources, "storage: true")
	}
	if a.has("volume") {
		v := a.obj("volume")
		resources = append(resources, fmt.Sprintf("volume: { sizeGi: %s, mountPath: %s }", v.str("size_gi"), yamlString(v.need("mount_path"))))
	}
	if resources != nil {
		lines = append(lines, "resources: { "+strings.Join(resources, ", ")+" }")
	}
	if env != nil {
		lines = append(append(lines, "env:"), env...)
	}
	if secrets != nil {
		lines = append(append(lines, "secrets:"), secrets...)
	}
	return strings.Join(lines, "\n") + "\n"
}

func export(c *cli, args args) int {
	text, path := spec(c.findApp(args.str("name")).obj), args.str("output")
	if path == "" {
		fmt.Fprint(c.out, text)
		return 0
	}
	if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
		fail("Can't write %s: %s.", path, reason(err))
	}
	c.print("Wrote %s. Secret values are not exported; pass them with --secret when you apply.", path)
	return 0
}

func deleteApp(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	if !args.on("yes") {
		fail("This permanently deletes %s and destroys its database and storage data. "+
			"Run again with --yes to confirm: picopaas delete %s --yes", a.name(), a.name())
	}
	c.send("DELETE", a.path(""), nil)
	c.print("Deleted %s.", a.name())
	return 0
}

func events(c *cli, args args) int {
	list := c.list("GET", c.findApp(args.str("name")).path("/events"))
	if len(list) == 0 {
		c.print("No restart events.")
	}
	for _, e := range list {
		c.print("%-10s %-8s %s", ago(e.str("at")), e.str("kind"), e.str("message"))
	}
	return 0
}

func versions(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	list := c.list("GET", a.path("/image-history"))
	if len(list) == 0 {
		c.print("No earlier versions yet. Versions are recorded once an image has run successfully.")
		return 0
	}
	for _, v := range list {
		mark := ""
		if v.has("current") {
			mark = "  (current)"
		}
		c.print("%s  %s  %s%s", v.str("digest"), ago(v.str("created_at")), v.str("image_ref"), mark)
	}
	c.print("Roll back with: picopaas rollback %s DIGEST", a.name())
	return 0
}

func rollback(c *cli, args args) int {
	a, digest := c.findApp(args.str("name")), args.str("digest")
	c.send("POST", a.path("/rollback"), body("digest", digest))
	c.print("Rolling %s back to %s. Check progress: picopaas status %s", a.name(), digest, a.name())
	return 0
}

func usage(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	if !a.has("want_db") && !a.has("want_storage") {
		c.print("%s has no database or storage bucket.", a.name())
	}
	for _, kind := range [][2]string{{"want_db", "database"}, {"want_storage", "storage"}} {
		if !a.has(kind[0]) {
			continue
		}
		u := c.obj("GET", a.path("/"+kind[1]+"/usage"), nil)
		text := u.mb("size_bytes") + " / " + u.mb("limit_bytes") + " MB"
		if u.has("over_quota") {
			text += "  OVER CAP, read-only"
		}
		c.print("%-10s %s", kind[1]+":", text)
		for _, p := range u.list("top_prefixes") {
			c.print("  %s  %s MB, %s objects", p.str("prefix"), p.mb("size_bytes"), p.str("objects"))
		}
	}
	return 0
}

func domain(c *cli, args args) int {
	a := c.findApp(args.str("name"))
	r := a.obj
	switch {
	case args.on("remove"):
		c.send("DELETE", a.path("/domain"), nil)
		c.print("Removed the custom domain from %s.", a.name())
		return 0
	case args.str("host") != "":
		r = c.obj("PUT", a.path("/domain"), body("host", args.str("host")))
	case args.on("verify"):
		r = c.obj("POST", a.path("/domain/verify"), nil)
	}
	if !r.has("custom_domain") {
		c.print("%s has no custom domain. Add one with: picopaas domain %s --set HOST", a.name(), a.name())
		return 0
	}
	d := r.obj("custom_domain")
	c.print("domain:   %s (%s)", d.str("host"), d.str("status"))
	if !d.is("status", "active") {
		c.print("TXT:      %s = %s", d.str("challenge_host"), d.str("challenge_token"))
		c.print("CNAME:    %s -> %s", d.str("host"), d.str("cname_target"))
		c.print("Then run: picopaas domain %s --verify", a.name())
	}
	if d.has("error") {
		c.print("problem:  %s", d.str("error"))
	}
	return 0
}

func adminRestore(c *cli, args args) int {
	ref := args.str("to")
	var hits []obj
	var ids []string
	for _, a := range c.list("GET", "/admin/apps") {
		if a.is("name", ref) || a.str("id") == ref {
			hits = append(hits, a)
			ids = append(ids, fmt.Sprintf("%s (%s)", a.str("id"), py.Str(a.opt("owner_email"))))
		}
	}
	switch len(hits) {
	case 0:
		fail("No app named or numbered %s.", ref)
	case 1:
	default:
		fail("More than one app is named %s: %s. Pass the numeric id.", ref, strings.Join(ids, ", "))
	}
	target := hits[0]
	run := c.obj("POST", "/admin/backups/"+string(args.int("run_id"))+"/restore",
		body("target_app_id", target.need("id"), "overwrite_source", args.on("overwrite_source")))
	c.print("Restore queued as run %s into %s (app %s); it starts within a minute and replaces what is there. "+
		"Watch it: GET /apps/%s/backups", run.str("id"), target.str("name"), target.str("id"), target.str("id"))
	return 0
}
