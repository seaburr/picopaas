// Package redact masks what looks like a secret in log lines. Port of app/log_redact.py. It can't know every format, so
// programs shouldn't log secrets in the first place.
package redact

import (
	"regexp"
	"strings"
)

const Mask = "<redacted>"

// Go's \b, \s and \w only know ASCII. A word's start is matched with the character before it, which every rule keeps.
const (
	word  = `\p{L}\p{N}_`
	space = `\s\x0b\x1c-\x1f\x{85}\p{Z}`
	start = `(^|[^` + word + `])`
	is    = `[` + space + `]*[:=][` + space + `]*`
)

var rules = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?i)` + start + `((?:proxy-)?authorization"?` + is + `"?)(?:(?:bearer|basic|token)[` + space + `]+)?[^` + space + `",;]+`), "${1}${2}" + Mask},
	{regexp.MustCompile(`(?i)` + start + `(bearer|basic)[` + space + `]+[a-z0-9._~+/=-]{8,}`), "${1}${2} " + Mask},
	{regexp.MustCompile(start + `eyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]*`), "${1}" + Mask}, // JWT
	{regexp.MustCompile(`pp_(?:sk|dh)_[0-9a-fA-F]{16,}`), Mask},                                            // API keys, deploy hook tokens
	{regexp.MustCompile(start + `gAAAA[A-Za-z0-9_=-]{20,}`), "${1}" + Mask},                                // Fernet token
	{nil, ""}, // keys, below
	{regexp.MustCompile(`(?i)(X-Amz-(?:Signature|Credential|Security-Token)|Signature|AWSAccessKeyId|sig)=[^&` + space + `"']+`), "${1}=" + Mask},
	{regexp.MustCompile(`(://[^/` + space + `:@]+):[^@` + space + `/]+@`), "${1}:" + Mask + "@"},
	{regexp.MustCompile(`(?i)` + start + `((?:set-)?cookie"?` + is + `"?)[^\r\n]*`), "${1}${2}" + Mask},
	{regexp.MustCompile(start + `session=[A-Za-z0-9._-]{10,}`), "${1}session=" + Mask},
	{regexp.MustCompile(`(?i)([` + word + `.-]*(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|fernet)[` + word + `.-]*` +
		`["']?` + is + `["']?)[^` + space + `"',;&}]+`), "${1}" + Mask},
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`), Mask},
}

// Line masks the secrets in a line.
func Line(s string) string {
	for _, r := range rules {
		if r.re == nil {
			s = keys(s)
		} else {
			s = r.re.ReplaceAllString(s, r.with)
		}
	}
	return s
}

var encoded = regexp.MustCompile(`[A-Za-z0-9_-]+=`)

// keys masks 32 bytes in URL-safe base64, which is what a Fernet key looks like: 43 characters and one =.
func keys(s string) string {
	var b strings.Builder
	from := 0
	for _, m := range encoded.FindAllStringIndex(s, -1) {
		if after := s[m[1]:]; m[1]-m[0] == 44 && (after == "" || after[0] != '=' && !encoded.MatchString(after[:1]+"=")) {
			b.WriteString(s[from:m[0]] + Mask)
			from = m[1]
		}
	}
	return b.String() + s[from:]
}
