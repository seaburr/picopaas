package kaisen

import (
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyval"
)

// Which files the builder may write. Port of app/kaisen/paths.py.

// ToolError is a tool call that failed in a way the model can read and react to.
type ToolError string

func (e ToolError) Error() string { return string(e) }

// CleanPath is the one spelling of a path inside a project.
func CleanPath(p string) (string, error) {
	segments := strings.Split(p, "/")
	switch {
	case pyval.Strip(p) == "":
		return "", ToolError("path must be a non-empty string")
	case strings.ContainsAny(p, "\x00\\") || utf8.RuneCountInString(p) > 200:
		return "", ToolError("invalid path")
	case strings.HasPrefix(p, "/"):
		return "", ToolError("absolute paths are not allowed: use a path relative to the project root, " +
			`for example "app.py" instead of "/app/app.py"`)
	case slices.Contains(segments, ".."):
		return "", ToolError("'..' is not allowed in paths")
	}
	n := path.Clean(p)
	if n == "." || pyval.Strip(n) == "" {
		return "", ToolError("invalid path")
	}
	for s := range strings.SplitSeq(lower(n), "/") {
		if s == ".git" || s == ".github" {
			return "", ToolError(".git/ and .github/ are not writable")
		}
	}
	return n, nil
}

// normal is Python's posixpath.normpath, which keeps two leading slashes.
func normal(p string) string {
	n := path.Clean(p)
	if strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///") {
		return "/" + n
	}
	return n
}

// OfUploads reports whether a path belongs to the files that people uploaded, or to their list in the bundle.
func OfUploads(p string) bool {
	n := lower(normal(strings.ReplaceAll(p, `\`, "/")))
	first, _, _ := strings.Cut(n, "/")
	return first == "uploads" || first == "references" || n == ".kaisen-uploads.json"
}

var (
	keyEndings   = []string{"pem", "key", "p12", "pfx", "jks", "keystore", "ppk", "gpg", "kdbx"}
	keyPrefixes  = []string{"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"}
	notServed    = []string{"env", "tfstate", "tfvars", "sqlite", "sqlite3", "db", "sql", "dump", "bak", "swp", "swo", "orig", "old", "log", "php", "py", "pyc", "rb", "pl", "sh", "cgi", "asp", "aspx", "jsp"}
	notServedPre = []string{"wp-config.php", "secrets.", "secret.", "credentials", "docker-compose", "service-account"}
	notServedAll = []string{"kaisen.json", "dockerfile", "thumbs.db", "node_modules", "__pycache__", "composer.json", "composer.lock"}
)

func startsWithAny(s string, all []string) bool {
	return slices.ContainsFunc(all, func(p string) bool { return strings.HasPrefix(s, p) })
}

// ending is what follows the last dot, or nothing.
func ending(s string) string {
	if i := strings.LastIndexByte(s, '.'); i >= 0 {
		return s[i+1:]
	}
	return ""
}

// HoldsSecrets reports whether a path is for environment files, private keys or keystores, which never belong in a build.
func HoldsSecrets(p string) bool {
	for s := range strings.SplitSeq(lower(p), "/") {
		if strings.HasPrefix(s, ".env") || strings.HasSuffix(s, ".env") || startsWithAny(s, keyPrefixes) || slices.Contains(keyEndings, ending(s)) {
			return true
		}
	}
	return false
}

// neverServed reports whether the preview would refuse to serve this name, even inside public/.
func neverServed(p string) bool {
	for s := range strings.SplitSeq(lower(p), "/") {
		if strings.HasPrefix(s, ".") || strings.HasSuffix(s, "~") || slices.Contains(notServedAll, s) || startsWithAny(s, notServedPre) || slices.Contains(notServed, ending(s)) {
			return true
		}
	}
	return false
}

// MayWrite refuses names that the builder must not create. The path is already clean.
func MayWrite(p string) error {
	switch {
	case HoldsSecrets(p):
		return ToolError("refused: .env files, private keys and keystores must not be written into a project. " +
			"Read credentials from environment variables, ask the human to add them under Build secrets " +
			"(ask_human), and document the variable names in README.md.")
	case strings.HasPrefix(lower(p), "public/") && neverServed(p):
		return ToolError("refused: files in public/ are served to everyone, and this name (a dotfile, backup, database, log, " +
			"config or server source file) is never served. Keep it out of public/.")
	}
	return nil
}

// lower is Python's str.lower(), which differs from Go's in one letter.
func lower(s string) string { return strings.ToLower(strings.ReplaceAll(s, "İ", "i\u0307")) }
