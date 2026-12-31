package kaisen

import (
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/seaburr/picopaas/server/internal/pyval"
)

// Finds credentials in text that a person typed, a file they uploaded or a file the builder wrote. It names the kind and
// the line, never the value. It guards against pasting a key by accident: it isn't data loss prevention, and it favors few
// false alarms. Port of app/kaisen/secretscan.py.

// Hit is a credential that was found.
type Hit struct {
	Kind string
	Line int
}

// token is one provider's kind of key. Python's \b sees letters of every alphabet and Go's only ASCII ones, so the word
// boundaries are checked in code: before says that one has to come first, after that one has to follow.
type token struct {
	kind          string
	before, after bool
	parts         []string // one of these is in every match: a quick test that spares most lines the expression
	rx            *regexp.Regexp
}

var tokens = []token{
	{"a private key", false, false, []string{"PRIVATE KEY-----"}, regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"an Anthropic API key", false, false, []string{"sk-ant-"}, regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{10,}`)},
	{"an OpenAI-style API key", true, false, []string{"sk-"}, regexp.MustCompile(`sk-(?:proj-)?[A-Za-z0-9_-]{32,}`)},
	{"a PicoPaaS API key", false, false, []string{"pp_sk_"}, regexp.MustCompile(`pp_sk_[A-Za-z0-9]{10,}`)},
	{"a GitHub token", false, false, []string{"gh", "github_pat_"}, regexp.MustCompile(`(?:ghp_|gho_|ghs_|ghu_|ghr_|github_pat_)[A-Za-z0-9_]{20,}`)},
	{"an AWS access key", true, true, []string{"AKIA", "ASIA"}, regexp.MustCompile(`(?:AKIA|ASIA)[0-9A-Z]{16}`)},
	{"a Slack token", true, false, []string{"xox"}, regexp.MustCompile(`xox[abprs]-[A-Za-z0-9-]{10,}`)},
	{"a Stripe key", true, false, []string{"k_live_"}, regexp.MustCompile(`(?:sk|rk)_live_[A-Za-z0-9]{16,}`)},
	{"a Google API key", true, true, []string{"AIza"}, regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`)},
	{"a DigitalOcean token", true, false, []string{"_v1_"}, regexp.MustCompile(`do[opr]_v1_[a-f0-9]{40,}`)},
	{"a JSON web token", false, false, []string{"eyJ"}, regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)},
}

// Without regard to case, Python takes ı and İ for an i as well, and Go doesn't.
const (
	named = `(?i)(?:password|passwd|secret|token|ap[iıİ][_-]?key)[A-Za-zıİ0-9_]{0,16}["']?[\s\x0b\x1c-\x1f\x{85}\p{Z}]*[:=][\s\x0b\x1c-\x1f\x{85}\p{Z}]*["']`
	value = `([A-Za-zıİ0-9_+/=.~-]{16,})`
)

var (
	assigned       = regexp.MustCompile(named + `?` + value)
	assignedQuoted = regexp.MustCompile(named + value + `["']`)
	madeUp         = regexp.MustCompile(`(?i)example|your|fake|dummy|placeholder|changeme|change-me|not-a|test|sample|xxxx|\*\*\*|todo|env`)
	madeUpInText   = regexp.MustCompile(`(?i)example|your|placeholder|changeme|change-me|xxxx|\*\*\*|process\.env|env[iıİ]ron|getenv`)
	databaseURL    = regexp.MustCompile(`(?i)[a-zıİ][a-zıİ0-9+.-]{1,20}://[^\s\x0b\x1c-\x1f\x{85}\p{Z}/:@"']{1,64}:([^\s\x0b\x1c-\x1f\x{85}\p{Z}/@"'<>{}$]{8,64})@`)
	shownURL       = regexp.MustCompile(`(?i)^(?:%s|\*|x{4})`) // a password that only stands for one
	weakPassword   = regexp.MustCompile(`(?i)pass(word)?\p{Nd}*$|^(postgres|mysql|root|adm[iıİ]n|secret|user)\p{Nd}*$`)

	base64Long = regexp.MustCompile(`[A-Za-z0-9+/]{60,}={0,2}`)
	base64Any  = regexp.MustCompile(`[A-Za-z0-9+/_-]{16,}`)
	hexRun     = regexp.MustCompile(`(?:[0-9a-fA-F]{2}){16,}`)
	base32Run  = regexp.MustCompile(`[A-Za-z2-7]{26,}={0,6}`)
	entity     = regexp.MustCompile(`&(?:#[0-9]+;?|#[xX][0-9a-fA-F]+;?|[^\t\n\f <&#;]{1,32};?)`)
)

// word reports whether r is a letter, digit or underscore to Python's \w.
func word(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// boundary reports whether a word starts or ends at byte i.
func boundary(s string, i int) bool {
	before, _ := utf8.DecodeLastRuneInString(s[:i])
	after, _ := utf8.DecodeRuneInString(s[i:])
	return (i > 0 && word(before)) != (i < len(s) && word(after))
}

// matches yields each match of rx that ok accepts, as Python would if the condition were part of the expression.
func matches(rx *regexp.Regexp, s string, ok func(at []int) bool) func(func([]int) bool) {
	return func(yield func([]int) bool) {
		for pos := 0; pos < len(s); {
			at := rx.FindStringSubmatchIndex(s[pos:])
			if at == nil {
				return
			}
			for i := range at {
				if at[i] >= 0 {
					at[i] += pos
				}
			}
			if !ok(at) {
				_, n := utf8.DecodeRuneInString(s[at[0]:])
				pos = at[0] + n
				continue
			}
			if !yield(at) {
				return
			}
			pos = max(at[1], at[0]+1)
		}
	}
}

// tokenKind is the kind of the provider's key in a line. Decoded text has no word boundaries to rely on.
func tokenKind(line string, decoded bool) string {
	for _, t := range tokens {
		found := false
		for _, p := range t.parts {
			found = found || strings.Contains(line, p)
		}
		if !found {
			continue
		}
		for at := range matches(t.rx, line, func(at []int) bool {
			return (!t.before || decoded || boundary(line, at[0])) && (!t.after || boundary(line, at[1]))
		}) {
			if !strings.Contains(line[at[0]:at[1]], "EXAMPLE") {
				return t.kind
			}
			break
		}
	}
	return ""
}

// mixed reports whether s has both a digit and a letter, as real passwords and keys do.
func mixed(s string) bool {
	return strings.ContainsFunc(s, isDigit) && strings.ContainsFunc(s, unicode.IsLetter)
}

func lineKind(line string, code bool) string {
	if kind := tokenKind(line, false); kind != "" {
		return kind
	}
	rx, fake := assigned, madeUpInText
	if code {
		rx, fake = assignedQuoted, madeUp
	}
	for _, m := range rx.FindAllStringSubmatch(line, -1) {
		if mixed(m[1]) && !fake.MatchString(m[1]) {
			return "a password, token or key assignment"
		}
	}
	if strings.Contains(line, "://") {
		for at := range matches(databaseURL, line, func(at []int) bool {
			return boundary(line, at[0]) && at[1] < len(line) && !shownURL.MatchString(line[at[2]:])
		}) {
			if v := line[at[2]:at[3]]; mixed(v) && !madeUp.MatchString(v) && !weakPassword.MatchString(v) {
				return "a database URL with a password"
			}
		}
	}
	return ""
}

// Scan finds the first thing in a document that looks like a credential. In code, which is what the builder writes, only
// quoted values count, and none that look made up.
func Scan(text string, code bool) *Hit {
	if hit := scanLines(text, code); hit != nil || code {
		return hit
	}
	for _, at := range base64Long.FindAllStringIndex(text, -1) {
		if dec, ok := strictBase64(text[at[0]:at[1]]); ok && utf8.Valid(dec) {
			if hit := scanLines(string(dec), false); hit != nil {
				return &Hit{hit.Kind, 1 + strings.Count(text[:at[0]], "\n")}
			}
		}
	}
	if hit := encodedToken(text, 0); hit != nil {
		return hit
	}
	return ScanToken(text)
}

func scanLines(text string, code bool) *Hit {
	n := 0
	for line := range strings.SplitSeq(text, "\n") {
		n++
		if kind := lineKind(line, code); kind != "" {
			return &Hit{kind, n}
		}
	}
	return nil
}

// strictBase64 decodes a run that may lack its padding but has nothing wrong with it.
func strictBase64(run string) ([]byte, bool) {
	data := strings.TrimRight(run, "=")
	pads := len(run) - len(data) + (4-len(run)%4)%4
	if len(data)%4 == 1 || pads != (4-len(data)%4)%4 {
		return nil, false
	}
	dec, err := base64.RawStdEncoding.DecodeString(data)
	return dec, err == nil
}

// latin1 reads each byte as one character.
func latin1(b []byte) string {
	out := make([]rune, len(b))
	for i, c := range b {
		out[i] = rune(c)
	}
	return string(out)
}

// encodedToken looks for a provider's key inside base64, then once more without the line breaks that base64 output has.
func encodedToken(text string, depth int) *Hit {
	if hit := encodedRuns(text, depth); hit != nil || depth > 0 {
		return hit
	}
	joined := strings.Map(func(r rune) rune {
		if pyval.Space(r) {
			return -1
		}
		return r
	}, text)
	if joined != text {
		if hit := encodedRuns(joined, depth); hit != nil {
			return &Hit{hit.Kind, 1}
		}
	}
	return nil
}

const inBase64 = " (base64-encoded)"

// encodedRuns decodes each run of base64 characters at all four alignments, so it finds a key wherever it sits in the
// encoded text, and up to two layers deep.
func encodedRuns(text string, depth int) *Hit {
	for _, at := range base64Any.FindAllStringIndex(text, -1) {
		run := strings.NewReplacer("-", "+", "_", "/").Replace(text[at[0]:at[1]])
		for off := range 4 {
			part := run[off:]
			if len(part)%4 == 1 {
				part = part[:len(part)-1]
			}
			raw, err := base64.RawStdEncoding.DecodeString(part)
			if err != nil {
				continue
			}
			dec := latin1(raw)
			kind := tokenKind(dec, true)
			if kind == "" && depth < 1 {
				if hit := encodedToken(dec, depth+1); hit != nil {
					kind = hit.Kind
				}
			}
			if kind != "" {
				return &Hit{strings.TrimSuffix(kind, inBase64) + inBase64, 1 + strings.Count(text[:at[0]], "\n")}
			}
		}
	}
	return nil
}

// plain undoes cheap disguises: fullwidth letters, invisible characters, accents, HTML entities and percent-encoding.
func plain(text string) string {
	t := strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cf, unicode.Mn, unicode.Me) {
			return -1
		}
		return r
	}, norm.NFKD.String(text))
	return unquote(entity.ReplaceAllStringFunc(t, character))
}

// character is what an HTML entity stands for, by Python's rules, which drop control characters.
func character(ref string) string {
	if !strings.HasPrefix(ref, "&#") {
		return html.UnescapeString(ref)
	}
	digits, base := strings.TrimSuffix(ref[2:], ";"), 10
	if digits[0] == 'x' || digits[0] == 'X' {
		digits, base = digits[1:], 16
	}
	n, err := strconv.ParseUint(digits, base, 32)
	switch {
	case err != nil, n > unicode.MaxRune, n >= 0xD800 && n < 0xE000, n == 0:
		return "\uFFFD"
	case n == '\r':
		return "\r"
	case n >= 0x80 && n < 0xA0: // Windows-1252
		return html.UnescapeString(fmt.Sprintf("&#%d;", n))
	case n < 0x20 && n != '\t' && n != '\n' && n != '\f', n == 0x7F, n >= 0xFDD0 && n < 0xFDF0, n&0xFFFE == 0xFFFE:
		return ""
	}
	return string(rune(n))
}

// unquote is urllib's: it decodes each stretch of ASCII by itself, and bytes that aren't UTF-8 become U+FFFD.
func unquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var out strings.Builder
	var run []byte
	flush := func() {
		for len(run) > 0 {
			r, n := utf8.DecodeRune(run)
			if r == utf8.RuneError && n == 1 {
				n = broken(run)
			}
			out.WriteRune(r)
			run = run[n:]
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			flush()
			out.WriteByte(s[i])
			continue
		}
		if s[i] == '%' && i+2 < len(s) {
			if b, err := hex.DecodeString(s[i+1 : i+3]); err == nil {
				run, i = append(run, b[0]), i+2
				continue
			}
		}
		run = append(run, s[i])
	}
	flush()
	return out.String()
}

// broken is how many bytes of a damaged UTF-8 sequence Python replaces with one U+FFFD: those that could have started a
// valid one.
func broken(b []byte) int {
	need, lo, hi := 0, byte(0x80), byte(0xBF)
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c >= 0xE0 && c <= 0xEF:
		need = 2
		if c == 0xE0 {
			lo = 0xA0
		} else if c == 0xED {
			hi = 0x9F
		}
	case c >= 0xF0 && c <= 0xF4:
		need = 3
		if c == 0xF0 {
			lo = 0x90
		} else if c == 0xF4 {
			hi = 0x8F
		}
	}
	n := 1
	for n <= need && n < len(b) && b[n] >= lo && b[n] <= hi {
		n, lo, hi = n+1, 0x80, 0xBF
	}
	return n
}

// otherToken is a provider's key written as hex digits or as base32.
func otherToken(text string) string {
	for _, run := range hexRun.FindAllString(text, -1) {
		raw, _ := hex.DecodeString(run)
		if kind := tokenKind(latin1(raw), true); kind != "" {
			return kind + " (hex-encoded)"
		}
	}
	for _, run := range base32Run.FindAllString(text, -1) {
		run = strings.ToUpper(strings.TrimRight(run, "="))
		raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(run)
		if n := len(run) % 8; err != nil || n == 1 || n == 3 || n == 6 { // no number of bytes has these lengths
			continue
		}
		if kind := tokenKind(latin1(raw), true); kind != "" {
			return kind + " (base32-encoded)"
		}
	}
	return ""
}

var invisible = strings.NewReplacer("\u00ad", "", "\u200b", "", "\u200c", "", "\u200d", "", "\u200e", "", "\u200f", "", "\u2060", "", "\ufeff", "")

// ScanToken finds a provider's key or a private key in what a person types into the conversation, plain or encoded.
// Ordinary words about passwords and settings pass.
func ScanToken(text string) *Hit {
	text = invisible.Replace(text)
	for i, t := range [2]string{text, plain(text)} {
		if i == 1 && t == text {
			break
		}
		n := 0
		for line := range strings.SplitSeq(t, "\n") {
			n++
			if kind := tokenKind(line, false); kind != "" {
				return &Hit{kind, n}
			}
		}
		if hit := encodedToken(t, 0); hit != nil {
			return hit
		}
		if kind := otherToken(t); kind != "" {
			return &Hit{kind, 1}
		}
	}
	return nil
}

// InChat is the answer to text with a credential that somebody typed.
func (h *Hit) InChat() string {
	return fmt.Sprintf("This text looks like it contains a credential (line %d: %s), so it was not sent. Remove it and try "+
		"again. A value the app needs goes under Build secrets, never in the conversation.", h.Line, h.Kind)
}

// InUpload is the answer to an uploaded file with a credential.
func (h *Hit) InUpload() string {
	return fmt.Sprintf("That file looks like it contains a credential (line %d: %s). Remove it and upload again; "+
		"put secrets in Build secrets instead.", h.Line, h.Kind)
}

// InTool is the answer to the builder when it tries to write a credential to a file.
func (h *Hit) InTool() string {
	return fmt.Sprintf("refused: this content looks like it contains a credential (line %d: %s); the value was not written. "+
		"Never put secrets in files. Read them from environment variables, ask the human to add them under Build secrets "+
		"(ask_human), and use an obviously fake value in tests and examples.", h.Line, h.Kind)
}

// isDigit is Python's str.isdigit(): decimal digits of every script, and digits that are raised, lowered or in circles.
func isDigit(r rune) bool { return unicode.IsDigit(r) || unicode.Is(otherDigits, r) }

var otherDigits = &unicode.RangeTable{
	R16: []unicode.Range16{{0xB2, 0xB3, 1}, {0xB9, 0xB9, 1}, {0x1369, 0x1371, 1}, {0x19DA, 0x19DA, 1}, {0x2070, 0x2070, 1}, {0x2074, 0x2079, 1},
		{0x2080, 0x2089, 1}, {0x2460, 0x2468, 1}, {0x2474, 0x247C, 1}, {0x2488, 0x2490, 1}, {0x24EA, 0x24EA, 1}, {0x24F5, 0x24FD, 1}, {0x24FF, 0x24FF, 1},
		{0x2776, 0x277E, 1}, {0x2780, 0x2788, 1}, {0x278A, 0x2792, 1}},
	R32:         []unicode.Range32{{0x10A40, 0x10A43, 1}, {0x10E60, 0x10E68, 1}, {0x11052, 0x1105A, 1}, {0x1F100, 0x1F10A, 1}},
	LatinOffset: 2,
}
