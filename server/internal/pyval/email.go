package pyval

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/unicode/runenames"
)

// Email normalizes an address like pydantic's EmailStr (the email-validator library without its DNS check): the domain is
// lowercased and in Unicode form, the local part keeps its case except for role names. An account's email is stored in
// this form, so a difference here would be a login that stops working. testdata/emails.json holds the library's verdicts.
//
// Messages are the library's, except for a malformed international domain, where the IDNA packages word it differently.
func Email(s string) (string, error) {
	if !utf8.ValidString(s) { // a string in Python can't hold these bytes
		return "", errors.New("The email address contains unsafe characters.")
	}
	if n := utf8.RuneCountInString(s); n > 2048 {
		return "", errors.New("Length must not exceed 2048 characters")
	}
	if strings.ContainsAny(s, "\r\n") {
		return "", errors.New("Carriage return and line feed characters are not allowed")
	}
	if m := pretty.FindStringSubmatch(s); m != nil { // Name <address>
		s = m[1]
	}
	s = Strip(s)

	left, right, err := splitAt(s, "@<")
	if err != nil {
		return "", err
	}
	named := strings.HasPrefix(right, "<")
	if named {
		name, quoted, err := unquote(strings.TrimRightFunc(left, unicode.IsSpace))
		if err != nil {
			return "", err
		}
		if !quoted {
			if bad := badChars(name, func(r rune) bool { return (atext(r) || r == ' ') && r != '.' }); bad != "" {
				return "", fmt.Errorf("The display name contains invalid characters when not quoted: %s.", bad)
			}
		}
		if err := unsafeChars(name, true); err != nil {
			return "", err
		}
		if !strings.Contains(right, ">") {
			return "", errors.New("An open angle bracket at the start of the email address has to be followed by a close angle bracket at the end.")
		}
		right = strings.TrimRight(right, " ")
		if !strings.HasSuffix(right, ">") {
			return "", errors.New("There can't be anything after the email address.")
		}
		if left, right, err = splitAt(right[1:len(right)-1], "@"); err != nil {
			return "", err
		}
	}
	domain := strings.TrimPrefix(right, "@")
	original := left + "@" + domain

	local, quoted, err := unquote(left)
	if err != nil {
		return "", err
	}
	if err := checkLocal(local, quoted); err != nil {
		return "", err
	}
	if n := norm.NFC.String(local); n != local {
		if err := checkLocal(n, quoted); err != nil {
			return "", fmt.Errorf("After Unicode normalization: %w", err)
		}
		local = n
	}
	if quoted {
		return "", errors.New("Quoting the part before the @-sign is not allowed here.")
	}
	if l := strings.ToLower(local); roleNames[l] {
		local = l
	}

	if domain == "" {
		return "", errors.New("There must be something after the @-sign.")
	}
	if strings.HasPrefix(domain, "[") && strings.HasSuffix(domain, "]") {
		return "", literal(domain[1 : len(domain)-1])
	}
	ascii, display, err := checkDomain(domain)
	if err != nil {
		return "", err
	}
	out := local + "@" + display
	if err := checkLength(original, out, local+"@"+ascii); err != nil {
		return "", err
	}
	if named {
		return "", errors.New("A display name and angle brackets around the email address are not permitted here.")
	}
	return out, nil
}

var pretty = func() *regexp.Regexp {
	const c = "[\\p{L}\\p{N}_.!#$%&'*+\\-/=?^`{|}~]"
	return regexp.MustCompile(`^\s*(?:(?:` + c + `+\s+)*` + c + `+|"[^"]+")?\s*<(.+)>\s*$`)
}()

var roleNames = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.Fields("info marketing sales support abuse noc security postmaster hostmaster usenet news webmaster www uucp ftp") {
		m[n] = true
	}
	return m
}()

func alnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}
func atext(r rune) bool    { return alnum(r) || strings.ContainsRune("._!#$%&'*+-/=?^`{|}~", r) }
func hostChar(r rune) bool { return alnum(r) || r == '-' || r == '.' || r >= 0x80 }

func splitAt(s, specials string) (left, right string, err error) {
	inQuote, escaped := false, false
	for i, r := range s {
		size := utf8.RuneLen(r)
		if size < 0 {
			size = 1
		}
		// A special character that combines with what follows isn't special ("<" + U+0338 is another character).
		if i+size < len(s) && s[i+size] >= 0x80 {
			end := min(len(s), i+size+4*31)
			for end < len(s) && !utf8.RuneStart(s[end]) {
				end++
			}
			if f, _ := utf8.DecodeRuneInString(norm.NFC.String(s[i:end])); f != r {
				continue
			}
		}
		switch {
		case inQuote:
			switch {
			case r == '\\' && !escaped:
				escaped = true
			case r == '"' && !escaped:
				inQuote = false
			default:
				escaped = false
			}
		case r == '"':
			inQuote = true
		case strings.ContainsRune(specials, r):
			return s[:i], s[i:], nil
		}
	}
	switch {
	case strings.Contains(s, "＠"):
		return "", "", errors.New(`The email address has the "full-width" at-sign (@) character instead of a regular at-sign.`)
	case strings.Contains(s, "﹫"):
		return "", "", errors.New(`The email address has the "small commercial at" character instead of a regular at-sign.`)
	}
	return "", "", errors.New("An email address must have an @-sign.")
}

func unquote(s string) (string, bool, error) {
	if !strings.HasPrefix(s, `"`) {
		return s, false, nil
	}
	var b strings.Builder
	escaped := false
	for i, r := range s[1:] {
		switch {
		case escaped:
			b.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped = true
		case r == '"':
			if rest := s[1+i+1:]; rest != "" {
				var shown []string
				for _, c := range rest {
					shown = append(shown, show(c))
				}
				return "", true, fmt.Errorf("Extra character(s) found after close quote: %s", strings.Join(shown, ", "))
			}
			return b.String(), true, nil
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), true, nil
}

func checkLocal(s string, quoted bool) error {
	if s == "" {
		return errors.New("There must be something before the @-sign.")
	}
	ascii := !strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 })
	bad := badChars(s, func(r rune) bool { return atext(r) || r >= 0x80 })
	dots := checkDots(s, "An email address cannot start with a %s.", "An email address cannot have a %s immediately before the @-sign.", false)
	switch {
	case bad == "" && dots == nil:
		if ascii {
			return nil
		}
		return unsafeChars(s, false)
	case quoted:
		if bad := badChars(s, func(r rune) bool { return r >= 0x20 && r != 0x7f }); bad != "" {
			return fmt.Errorf("The email address contains invalid characters in quotes before the @-sign: %s.", bad)
		}
		return unsafeChars(s, true)
	case bad != "":
		return fmt.Errorf("The email address contains invalid characters before the @-sign: %s.", bad)
	}
	return dots
}

func checkDots(s, start, end string, host bool) error {
	kinds := []struct{ c, name string }{{".", "period"}, {"-", "hyphen"}}
	for i, k := range kinds {
		if i == 1 && !host {
			break
		}
		if strings.HasSuffix(s, k.c) {
			return fmt.Errorf(end, k.name)
		}
		if strings.HasPrefix(s, k.c) {
			return fmt.Errorf(start, k.name)
		}
		if i == 0 && strings.Contains(s, "..") {
			return errors.New("An email address cannot have two periods in a row.")
		}
	}
	if host && (strings.Contains(s, ".-") || strings.Contains(s, "-.")) {
		return errors.New("An email address cannot have a period and a hyphen next to each other.")
	}
	return nil
}

func plural(n int) string {
	if n > 1 {
		return "s"
	}
	return ""
}

func over(n, limit int) string {
	return fmt.Sprintf("(%d character%s too many)", n-limit, plural(n-limit))
}

var (
	idnaMap    = idna.New(idna.MapForLookup(), idna.Transitional(false), idna.StrictDomainName(false))
	idnaStrict = idna.New(idna.ValidateForRegistration(), idna.BidiRule(), idna.StrictDomainName(true), idna.VerifyDNSLength(false)) // checkDomain words the length errors
	rldh       = regexp.MustCompile(`(?i)^..--`)
)

func checkDomain(s string) (ascii, display string, err error) {
	if n := utf8.RuneCountInString(s); n > 253 {
		return "", "", fmt.Errorf("The email address is too long after the @-sign %s.", over(n, 253))
	}
	if bad := badChars(s, hostChar); bad != "" {
		return "", "", fmt.Errorf("The part after the @-sign contains invalid characters: %s.", bad)
	}
	if err := unsafeChars(s, false); err != nil {
		return "", "", err
	}
	international := strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 })
	if s = strings.ToLower(s); international {
		if s, err = idnaMap.ToUnicode(s); err != nil {
			return "", "", errors.New("The part after the @-sign contains invalid characters.")
		}
		if bad := badChars(s, hostChar); bad != "" {
			return "", "", fmt.Errorf("The part after the @-sign contains invalid characters after Unicode normalization: %s.", bad)
		}
	}
	if err := checkDots(s, "An email address cannot have a %s immediately after the @-sign.", "An email address cannot end with a %s.", true); err != nil {
		return "", "", err
	}
	for label := range strings.SplitSeq(s, ".") {
		if rldh.MatchString(label) && !strings.HasPrefix(label, "xn") {
			return "", "", errors.New("An email address cannot have two letters followed by two dashes immediately after the @-sign or after a period, except Punycode.")
		}
	}
	ascii = s
	if strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 }) {
		if ascii, err = idnaStrict.ToASCII(s); err != nil {
			return "", "", errors.New("The part after the @-sign is invalid.")
		}
	}
	if len(ascii) > 253 {
		return "", "", fmt.Errorf("The email address is too long after the @-sign (%d byte%s too many after IDNA encoding).", len(ascii)-253, plural(len(ascii)-253))
	}
	for label := range strings.SplitSeq(ascii, ".") {
		if len(label) > 63 {
			return "", "", fmt.Errorf("After the @-sign, periods cannot be separated by so many characters %s.", over(len(label), 63))
		}
	}
	if !strings.Contains(ascii, ".") {
		return "", "", errors.New("The part after the @-sign is not valid. It should have a period.")
	}
	if last := ascii[len(ascii)-1]; last < 'a' || last > 'z' {
		return "", "", errors.New("The part after the @-sign is not valid. It is not within a valid top-level domain.")
	}
	for _, d := range []string{"arpa", "invalid", "local", "localhost", "onion", "test"} {
		if ascii == d || strings.HasSuffix(ascii, "."+d) {
			return "", "", errors.New("The part after the @-sign is a special-use or reserved name that cannot be used with email.")
		}
	}
	if !strings.Contains(ascii, "xn--") {
		return ascii, ascii, nil
	}
	if display, err = idnaStrict.ToUnicode(ascii); err != nil {
		return "", "", errors.New("The part after the @-sign is not valid IDNA.")
	}
	return ascii, display, unsafeChars(display, false)
}

func literal(s string) error {
	addr, is6 := s, len(s) >= 5 && strings.EqualFold(s[:5], "ipv6:")
	if is6 {
		addr = s[5:]
	}
	switch _, err := netip.ParseAddr(addr); {
	case !is6 && strings.Trim(s, "0123456789.") != "":
		if !strings.Contains(s, ":") {
			return errors.New("The part after the @-sign in brackets is not an IPv4 address and has no address literal tag.")
		}
		if bad := badChars(s, func(r rune) bool { return r >= '!' && r <= 'ú' }); bad != "" {
			return fmt.Errorf("The part after the @-sign contains invalid characters in brackets: %s.", bad)
		}
		return errors.New("The part after the @-sign contains an invalid address literal tag in brackets.")
	case err != nil: // the library adds what Python's ipaddress module says about it
		return errors.New("The address in brackets after the @-sign is not valid.")
	}
	return errors.New("A bracketed IP address after the @-sign is not allowed here.")
}

func checkLength(original, normalized, ascii string) error {
	for i, a := range []string{original, normalized, ascii} {
		diff := len(a) - 254
		if diff <= 0 {
			continue
		}
		switch {
		case i == 1:
			return fmt.Errorf("The email address is too long after normalization (%d byte%s too many).", diff, plural(diff))
		case i == 2:
			return fmt.Errorf("The email address is too long when the part after the @-sign is converted to IDNA ASCII (%d byte%s too many).", diff, plural(diff))
		}
		widest := 1
		for _, r := range a {
			widest = max(widest, utf8.RuneLen(r))
		}
		if low := max(1, diff/widest); low != diff {
			return fmt.Errorf("The email address is too long (%d-%d character%s too many).", low, diff, plural(diff))
		}
		return fmt.Errorf("The email address is too long (%d character%s too many).", diff, plural(diff))
	}
	return nil
}

func unsafeChars(s string, allowSpace bool) error {
	bad := map[rune]bool{}
	first := true
	for _, r := range s {
		switch {
		case unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S):
		case unicode.Is(unicode.M, r):
			bad[r] = first
		case unicode.Is(unicode.Zs, r):
			bad[r] = !allowSpace
		default:
			bad[r] = true
		}
		first = false
	}
	var rs []rune
	for r, b := range bad {
		if b {
			rs = append(rs, r)
		}
	}
	if len(rs) == 0 {
		return nil
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i] < rs[j] })
	shown := make([]string, len(rs))
	for i, r := range rs {
		shown[i] = show(r)
	}
	return fmt.Errorf("The email address contains unsafe characters: %s.", strings.Join(shown, ", "))
}

// badChars lists the characters of s that ok refuses, or "".
func badChars(s string, ok func(rune) bool) string {
	seen := map[string]bool{}
	var out []string
	for _, r := range s {
		if d := ""; !ok(r) {
			if d = show(r); !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// show displays a character safely: quoted, or by its Unicode name, or as a code point.
func show(r rune) string {
	switch {
	case r == '\\':
		return `"\"`
	case r == '\'':
		return `"'"`
	case unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S):
		return "'" + string(r) + "'"
	}
	if n := runenames.Name(r); n != "" && !strings.HasPrefix(n, "<") {
		return n
	}
	if r < 0xffff {
		return fmt.Sprintf("U+%04X", r)
	}
	return fmt.Sprintf("U+%08X", r)
}
