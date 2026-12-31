package kaisen

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// What the builder is told about a file right after writing it. Port of app/kaisen/checks.py: a problem is a warning, the file
// is written all the same, and nothing here runs any of it.

const maxShortName = 12

var (
	runtimes     = []any{"static", "python", "node"}
	manifestKeys = []string{"runtime", "start", "health", "database", "bucket", "volume", "test", "jobs", "foundation"}
	displays     = []any{"standalone", "fullscreen", "minimal-ui"}

	swCleans   = regexp.MustCompile(`addEventListener\(` + sp + `*['"]activate['"]|(?:^|[^\pL\pN_])onactivate(?:$|[^\pL\pN_])`)
	swGuards   = regexp.MustCompile(`(?:startsWith|includes|indexOf)\(` + sp + `*['"]/api/`)
	swRemember = regexp.MustCompile(`\.(?:addAll|add|put)\(`)
)

// Warnings are lines to add to a tool's result. foundation: the build uses the library, so files can't stand in its way.
func Warnings(cfg *config.Config, path, content string, foundation bool) string {
	var found []string
	if foundation {
		if s := shadowProblem(path); s != "" {
			found = append(found, s)
		}
		if path == required {
			found = append(found, RequirementProblems(content)...)
		}
	}
	name := path[strings.LastIndex(path, "/")+1:]
	switch {
	case strings.HasSuffix(path, ".py"):
		if err := checkPython(content); err != nil {
			found = append(found, err.Error())
		}
	case strings.HasSuffix(path, ".json"), strings.HasSuffix(path, ".webmanifest"):
		v, err := pyjson.UnmarshalText(content)
		var wrong *pyjson.SyntaxError
		switch {
		case errors.As(err, &wrong):
			line := 1 + strings.Count(string([]rune(content)[:wrong.Pos]), "\n")
			found = append(found, fmt.Sprintf("invalid JSON at line %d: %s", line, wrong.Msg))
		case err != nil:
			found = append(found, "JSON is nested too deeply to parse")
		case path == manifestPath:
			found = append(found, manifestProblems(cfg, content, v)...)
		case name == "manifest.json" || strings.HasSuffix(path, ".webmanifest"):
			found = append(found, webAppProblems(v)...)
		}
	}
	if name == "sw.js" {
		if strings.Contains(content, "caches.") && !swCleans.MatchString(content) {
			found = append(found, "service worker uses caches but has no activate handler, so old caches are never deleted")
		}
		if strings.Contains(content, "/api/") && swRemember.MatchString(content) && !swGuards.MatchString(content) {
			found = append(found, "service worker mentions /api/ and writes to a cache: keep API and authenticated responses network-only")
		}
	}
	var b strings.Builder
	for _, s := range found {
		b.WriteString("\nWARNING: " + s)
	}
	return b.String()
}

func names(all []any) string {
	out := make([]string, len(all))
	for i, v := range all {
		out[i] = v.(string)
	}
	return strings.Join(out, ", ")
}

func manifestProblems(cfg *config.Config, content string, v any) (out []string) {
	m, ok := v.(pyjson.Obj)
	if !ok {
		return []string{"kaisen.json must be a JSON object"}
	}
	var unknown []string
	for _, kv := range m {
		if !slices.Contains(manifestKeys, kv.K) {
			unknown = append(unknown, kv.K)
		}
	}
	if slices.Sort(unknown); unknown != nil {
		out = append(out, "kaisen.json has unknown key(s): "+strings.Join(unknown, ", ")+" (known: "+strings.Join(manifestKeys, ", ")+")")
	}
	runtime, ok := m.Get("runtime")
	if ok && !among(runtimes, runtime) {
		out = append(out, `kaisen.json "runtime" must be one of `+names(runtimes)+" (got "+repr(runtime)+")")
	}
	start := get(m, "start")
	if _, isText := start.(string); start != nil && !isText {
		out = append(out, `kaisen.json "start" must be a command string`)
	} else if runtime == "python" && clean(text(start)) == "" {
		out = append(out, `kaisen.json: the "python" runtime requires a "start" command`)
	}
	if health := get(m, "health"); health != nil && !strings.HasPrefix(text(health), "/") {
		out = append(out, `kaisen.json "health" must be a path starting with "/"`)
	}
	if _, err := Want(map[string]string{manifestPath: content}, cfg); err != nil { // the rules that a deployment applies
		out = append(out, err.Error())
	}
	return append(out, foundationProblems(m)...)
}

func webAppProblems(v any) (out []string) {
	m, ok := v.(pyjson.Obj)
	if !ok {
		return []string{"web app manifest must be a JSON object"}
	}
	for _, k := range []string{"name", "short_name"} {
		if clean(text(get(m, k))) == "" {
			out = append(out, `web app manifest needs a "`+k+`"`)
		}
	}
	if len([]rune(text(get(m, "short_name")))) > maxShortName {
		out = append(out, fmt.Sprintf(`web app manifest "short_name" is longer than %d characters`, maxShortName))
	}
	if text(get(m, "start_url")) == "" {
		out = append(out, `web app manifest needs a "start_url" (use "/")`)
	}
	if !among(displays, get(m, "display")) {
		out = append(out, `web app manifest "display" should be one of `+names(displays)+" to be installable")
	}
	icons, _ := get(m, "icons").([]any)
	if len(icons) == 0 {
		out = append(out, `web app manifest needs a non-empty "icons" list`)
	}
	for i, v := range icons {
		icon, _ := v.(pyjson.Obj)
		if text(get(icon, "src")) == "" || text(get(icon, "sizes")) == "" || text(get(icon, "type")) == "" {
			out = append(out, fmt.Sprintf(`web app manifest icon #%d needs "src", "sizes" and "type"`, i+1))
		}
	}
	return out
}
