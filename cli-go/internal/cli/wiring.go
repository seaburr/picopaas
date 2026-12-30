package cli

import (
	"slices"
	"strings"

	"github.com/seaburr/picopaas/cli/internal/py"
)

func wiring(c *cli, args args) int {
	raw := c.json("GET", c.findApp(args.str("name")).path("/wiring"), nil)
	if args.on("json") {
		c.print("%s", py.Indented(raw))
		return 0
	}
	w := asObj(raw)
	a := asObj(w.need("app"))
	latest := func(key string) string { // per pod, or from an older server the total
		v, ok := py.Obj(a).Get(key + "_per_pod")
		if !ok {
			v = a.opt(key)
		}
		if v == nil {
			return "-"
		}
		return py.Str(v)
	}
	c.print("%s: %s, %s replica(s), cpu %s/%sm, memory %s/%s MB per pod, %s restarts", a.str("name"), a.str("health"), a.str("replicas"),
		latest("latest_cpu_m"), a.str("cpu_m_limit"), latest("latest_memory_mb"), a.str("memory_mb_limit"), a.or("restarts", "0"))
	nodes := map[string]obj{}
	for _, n := range w.list("nodes") {
		nodes[n.str("id")] = n
	}
	order := []string{"routes", "service", "uses", "backed_up_to", "references"}
	rank := func(e obj) int {
		if i := slices.Index(order, e.str("kind")); i >= 0 {
			return i
		}
		return len(order)
	}
	edges := w.list("edges")
	slices.SortStableFunc(edges, func(x, y obj) int { return rank(x) - rank(y) })
	for _, e := range edges {
		kind, text := describe(e, nodes[e.str("from")], nodes[e.str("to")])
		c.print("  %s: %s", strings.ReplaceAll(kind, "_", " "), text)
	}
	return 0
}

// describe says what one connection is.
func describe(e, src, dst obj) (kind, text string) {
	get := func(o obj, key, missing string) string { // unlike obj.or, null is shown as None
		if v, ok := py.Obj(o).Get(key); ok {
			return py.Str(v)
		}
		return missing
	}
	kind = e.str("kind")
	from, to, d := get(src, "label", e.str("from")), get(dst, "label", e.str("to")), dst.obj("detail")
	switch {
	case kind == "routes" && e.is("from", "service"): // the Service in front of the pods, not a route of its own
		s := src.obj("detail")
		text = get(s, "port", "None") + " -> " + get(s, "target_port", "None") + ", "
		if s.opt("ready") == nil {
			return "service", text + get(s, "desired", "None") + " desired, running count unknown"
		}
		return "service", text + s.str("ready") + " of " + get(s, "desired", "None") + " endpoints ready (latest sample)"
	case kind == "routes":
		if src.has("status") {
			from += " (" + src.str("status") + ")"
		}
		return kind, from
	case kind == "uses":
		text = to + " [" + get(dst, "kind", "") + "] " + get(dst, "status", "")
		if d.has("cap_bytes") {
			used := "0.0"
			if d.has("used_bytes") {
				used = d.mb("used_bytes")
			}
			text += ", " + used + " / " + d.mb("cap_bytes") + " MB"
		} else if d.has("size_gi") {
			text += ", " + d.str("size_gi") + " GiB at " + get(d, "mount_path", "None")
		}
		return kind, text
	case kind == "backed_up_to": // from the resource to the backup repository
		last := "no successful backup yet"
		if d.has("last_success_at") {
			last = "last success " + ago(d.str("last_success_at"))
		}
		return kind, from + ": backups " + get(dst, "status", "?") + ", " + last
	}
	return kind, to + " (" + d.or("url", "-") + ") via " + get(e, "label", "None")
}
