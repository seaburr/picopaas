// Package spec has the rules for what an owner may ask for when they create or change an app: env vars, paths, and the YAML
// file that describes a whole app. Port of app/env_refs.py, app/health_path.py, part of app/volumes.py, and app/spec.py.
package spec

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyval"
)

const (
	valueMax     = 8192 // bytes in one env var value
	refsMax      = 16   // references in one env var value
	MountPathMax = 255
	HealthPath   = "/healthz" // the default
	caMountDir   = "/etc/picopaas"

	HealthTimeoutMin, HealthTimeoutMax = 1, 90 // seconds
	PortMin, PortMax                   = 1024, 65535
)

const space = `[\s\v\x1c-\x1f\x{85}\p{Z}]*` // Python's \s*

var (
	envKeyRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	refRE    = regexp.MustCompile(`\$\{\{` + space + `([a-z0-9_]+(?:\.[a-z0-9_]+)?)` + space + `\}\}`)
	healthRE = regexp.MustCompile(`^/[A-Za-z0-9._~!$&()*+,;=:@/%-]{0,254}$`)

	// refs are what `${{ }}` can name, sorted.
	refs = []string{"app.host", "app.url", "db.ca_cert", "db.ca_cert_body", "db.ca_file", "db.host", "db.name", "db.password", "db.port", "db.tls", "db.url",
		"db.user", "storage.access_key", "storage.bucket", "storage.endpoint", "storage.region", "storage.secret_key"}
)

// EnvKey checks an env var's name.
func EnvKey(key string) error {
	if envKeyRE.MatchString(key) {
		return nil
	}
	return Error(fmt.Sprintf("%s isn't a valid env var name. Use UPPER_SNAKE_CASE: capital letters, digits and underscores, not starting with a digit.", pyval.Repr(key)))
}

// EnvSize checks the length of an env var's value.
func EnvSize(value string) error {
	if len(value) <= valueMax {
		return nil
	}
	return Error(fmt.Sprintf("This value is %d bytes; an env var value can be at most %d KiB. Put large files in the app's bucket or image instead.", len(value), valueMax/1024))
}

// EnvValue checks that every `${{` in a value starts a reference that exists and that the app can have.
func EnvValue(value string, db, storage bool) error {
	started := strings.Count(value, "${{")
	if started == 0 {
		return nil
	}
	allowed := "${{ " + strings.Join(refs, " }}, ${{ ") + " }}"
	found := refRE.FindAllStringSubmatch(value, -1)
	if len(found) != started {
		return Error("A value containing '${{' may only contain complete references like ${{ db.url }} (lowercase, closed with '}}') mixed with plain text. Allowed: " + allowed)
	}
	if len(found) > refsMax {
		return Error(fmt.Sprintf("A value can contain at most %d references, this one has %d.", refsMax, len(found)))
	}
	for _, m := range found {
		ref := m[1]
		if !slices.Contains(refs, ref) {
			return Error(fmt.Sprintf("Unknown reference ${{ %s }}. Allowed: %s", ref, allowed))
		}
		if strings.HasPrefix(ref, "db.") && !db {
			return Error(fmt.Sprintf("${{ %s }} needs a database, but this app doesn't have one. Turn on the database option for this app, or remove the reference.", ref))
		}
		if strings.HasPrefix(ref, "storage.") && !storage {
			return Error(fmt.Sprintf("${{ %s }} needs a storage bucket, but this app doesn't have one. Turn on the storage bucket option for this app, or remove the reference.", ref))
		}
	}
	return nil
}

// Resolve replaces the references in an env var's value. What it puts in isn't looked at again.
func Resolve(value string, known map[string]string) (string, error) {
	if !strings.Contains(value, "${{") {
		return value, nil
	}
	if m := refRE.FindStringSubmatchIndex(pyval.Strip(value)); m != nil && m[0] == 0 && m[1] == len(pyval.Strip(value)) {
		value = pyval.Strip(value) // nothing but a reference: the space around it isn't meant
	}
	var err error
	out := refRE.ReplaceAllStringFunc(value, func(m string) string {
		v, ok := known[refRE.FindStringSubmatch(m)[1]]
		if !ok {
			err = Error("The value has a reference to something the app doesn't have.")
		}
		return v
	})
	return out, err
}

// Uses reports whether an env var's value has a reference to something of the kind: "db", "storage" or "app".
func Uses(value, kind string) bool {
	return slices.ContainsFunc(refRE.FindAllStringSubmatch(value, -1), func(m []string) bool { return strings.HasPrefix(m[1], kind+".") })
}

// CheckHealthPath checks the path of an app's HTTP health check.
func CheckHealthPath(p string) error {
	if p == "" {
		return Error("Health check path can't be empty. Start it with /, for example /healthz.")
	}
	if !healthRE.MatchString(p) {
		return Error("Health check path must start with / and use only letters, digits and URL-safe characters (up to 255).")
	}
	for seg := range strings.SplitSeq(strings.ToLower(p), "/") {
		if strings.ReplaceAll(seg, "%2e", ".") == ".." {
			return Error("Health check path can't contain .. segments.")
		}
	}
	return nil
}

var systemDirs = []string{"/proc", "/sys", "/dev", "/etc", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/tmp", "/run", "/var/run", "/var/lock"}

// MountPath checks where a volume goes and returns the path in its short form.
func MountPath(p string) (string, error) {
	p = pyval.Strip(p)
	within := func(dir string) bool { return p == dir || strings.HasPrefix(p, dir+"/") }
	switch {
	case !strings.HasPrefix(p, "/"):
		return "", Error("Mount path must be an absolute path starting with /, for example /data.")
	case utf8.RuneCountInString(p) > MountPathMax:
		return "", Error(fmt.Sprintf("Mount path must be %d characters or fewer.", MountPathMax))
	case !pyval.Printable(p) || strings.ContainsAny(p, " \t\\:,\"'"):
		return "", Error("Mount path can't contain spaces or special characters.")
	case slices.Contains(strings.Split(p, "/"), ".."):
		return "", Error("Mount path can't contain '..'.")
	}
	p = path.Clean(p)
	switch {
	case p == "/":
		return "", Error("Mount path can't be the root directory.")
	case within(caMountDir):
		return "", Error("Mount path can't be " + caMountDir + " or inside it: the platform mounts the database CA there.")
	}
	for _, dir := range systemDirs {
		if within(dir) {
			return "", Error("Mount path can't be " + dir + " or inside it. Pick an app directory such as /data.")
		}
	}
	return p, nil
}

// JobNameMax is in characters.
const JobNameMax = 40

const commandArgs, commandArg, commandLength = 32, 1024, 4096

var jobName = regexp.MustCompile("^[a-z0-9]([a-z0-9-]*[a-z0-9])?$")

// JobName reports whether a scheduled job can be called that.
func JobName(s string) bool { return len(s) <= JobNameMax && jobName.MatchString(s) }

// Command checks a program and its arguments. There is no shell unless it names one.
func Command(command []string) error {
	switch {
	case len(command) == 0:
		return Error("The command must be a non-empty list of arguments.")
	case len(command) > commandArgs:
		return Error(fmt.Sprintf("The command can have at most %d arguments.", commandArgs))
	}
	total := 0
	for _, a := range command {
		n := utf8.RuneCountInString(a)
		switch {
		case n == 0:
			return Error("Every argument must be a non-empty string.")
		case n > commandArg:
			return Error(fmt.Sprintf("An argument can be at most %d characters.", commandArg))
		case strings.Contains(a, "\x00"):
			return Error("Arguments can't contain NUL characters.")
		}
		total += n
	}
	if total > commandLength {
		return Error(fmt.Sprintf("The command can be at most %d characters in total.", commandLength))
	}
	return nil
}
