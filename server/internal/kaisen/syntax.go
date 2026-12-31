package kaisen

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// What can be said about a Python file without a parser for Python: brackets and strings that don't end, and wrong
// indentation. That is what a file that was cut off or badly edited looks like. Anything else shows up when the preview starts.

type syntaxError struct {
	line int
	text string
}

func (e *syntaxError) Error() string {
	return fmt.Sprintf("Python syntax error at line %d: %s", e.line, e.text)
}

type pyReader struct {
	s    string
	i    int
	line int // that i is in, from 1
	open []bracket

	indents []column
	opened  string // what the last line opened a block for, "" if it didn't
	colon   bool   // the last token so far is a colon outside of brackets
	colons  bool   // there was one
	first   string // word of the line
}

type bracket struct {
	c    byte
	line int
}

// column is an indentation, with tabs that go to every eighth column and with tabs as wide as a space. The two have to agree.
type column struct{ wide, narrow int }

var (
	pyWord   = regexp.MustCompile(`^[\pL_][\pL\pN\pM_]*`)
	pyPrefix = regexp.MustCompile(`(?i)^(?:[rubft]|br|rb|fr|rf|tr|rt)$`)
	headers  = []string{"if", "elif", "else", "for", "while", "try", "except", "finally", "with", "def", "class"}
	closers  = map[byte]byte{')': '(', ']': '[', '}': '{'}
)

// checkPython returns the first problem in a file, or nil.
func checkPython(s string) (err error) {
	if strings.ContainsRune(s, 0) {
		return refusal("Python source cannot be parsed: source code string cannot contain null bytes")
	}
	p := &pyReader{s: strings.ReplaceAll(strings.ReplaceAll(strings.TrimPrefix(s, "\ufeff"), "\r\n", "\n"), "\r", "\n"), line: 1, indents: []column{{}}}
	defer func() {
		switch r := recover().(type) {
		case nil:
		case *syntaxError:
			err = r
		default:
			panic(r)
		}
	}()
	for p.i < len(p.s) {
		p.logicalLine()
	}
	if p.opened != "" {
		last := strings.Count(p.s, "\n")
		if !strings.HasSuffix(p.s, "\n") {
			last++
		}
		p.failAt(last, "expected an indented block after %s", p.opened)
	}
	return nil
}

func (p *pyReader) failAt(line int, format string, args ...any) {
	panic(&syntaxError{line, fmt.Sprintf(format, args...)})
}

func (p *pyReader) at(s string) bool { return strings.HasPrefix(p.s[p.i:], s) }

func (p *pyReader) logicalLine() {
	var in column
	for ; p.i < len(p.s) && strings.IndexByte(" \t\f", p.s[p.i]) >= 0; p.i++ {
		switch p.s[p.i] {
		case ' ':
			in.wide, in.narrow = in.wide+1, in.narrow+1
		case '\t':
			in.wide, in.narrow = in.wide/8*8+8, in.narrow+1
		default:
			in = column{}
		}
	}
	if p.i == len(p.s) || p.s[p.i] == '#' || p.s[p.i] == '\n' {
		p.comment()
		return
	}
	p.indent(in)
	start := p.line
	p.first, p.colon, p.colons = "", false, false
	for p.i < len(p.s) {
		if p.s[p.i] == '\n' && len(p.open) == 0 {
			p.i++
			p.line++
			break
		}
		p.token()
	}
	if len(p.open) > 0 {
		b := p.open[len(p.open)-1]
		p.failAt(b.line, "'%c' was never closed", b.c)
	}
	if !p.colons && slices.Contains(headers, p.first) {
		if p.s[p.i-1] == '\n' {
			p.line--
		}
		p.failAt(p.line, "expected ':'")
	}
	if p.opened = ""; p.colon {
		switch what := p.first; what {
		case "def":
			p.opened = fmt.Sprintf("function definition on line %d", start)
		case "class":
			p.opened = fmt.Sprintf("class definition on line %d", start)
		default:
			p.opened = fmt.Sprintf("'%s' statement on line %d", what, start)
		}
	}
}

// comment skips the rest of a line that has no code, and its end.
func (p *pyReader) comment() {
	n := strings.IndexByte(p.s[p.i:], '\n')
	if n < 0 {
		p.i = len(p.s)
		return
	}
	p.i += n + 1
	p.line++
}

func (p *pyReader) indent(in column) {
	top := p.indents[len(p.indents)-1]
	if in.wide > top.wide != (in.narrow > top.narrow) || in.wide == top.wide && in.narrow != top.narrow {
		p.failAt(p.line, "inconsistent use of tabs and spaces in indentation")
	}
	switch {
	case in.wide > top.wide && p.opened == "":
		p.failAt(p.line, "unexpected indent")
	case in.wide > top.wide:
		p.indents = append(p.indents, in)
	case p.opened != "":
		p.failAt(p.line, "expected an indented block after %s", p.opened)
	}
	for p.indents[len(p.indents)-1].wide > in.wide {
		p.indents = p.indents[:len(p.indents)-1]
	}
	if p.indents[len(p.indents)-1].wide != in.wide {
		p.failAt(p.line, "unindent does not match any outer indentation level")
	}
}

// token reads one, or white space.
func (p *pyReader) token() {
	c := p.s[p.i]
	switch {
	case c == '\n':
		p.i++
		p.line++
		return
	case strings.IndexByte(" \t\f", c) >= 0:
		p.i++
		return
	case c == '#':
		if n := strings.IndexByte(p.s[p.i:], '\n'); n >= 0 {
			p.i += n
		} else {
			p.i = len(p.s)
		}
		return
	}
	p.colon = false
	if p.first == "" || p.first == "async" {
		p.first = pyWord.FindString(p.s[p.i:])
		if p.first == "" {
			p.first = "-" // the line doesn't start with a word
		}
	}
	switch {
	case c == '\\':
		if p.i++; p.i >= len(p.s) || p.at("\n") && p.i+1 == len(p.s) {
			p.failAt(p.line, "unexpected EOF while parsing")
		}
		if !p.at("\n") {
			p.failAt(p.line, "unexpected character after line continuation character")
		}
		p.i++
		p.line++
	case c == '"' || c == '\'':
		p.text("")
	case strings.IndexByte("([{", c) >= 0:
		p.open = append(p.open, bracket{c, p.line})
		p.i++
	case closers[c] != 0:
		p.close(c)
	case strings.IndexByte("$?`", c) >= 0:
		p.failAt(p.line, "invalid syntax")
	default:
		if w := pyWord.FindString(p.s[p.i:]); w != "" {
			p.i += len(w)
			if pyPrefix.MatchString(w) && (p.at(`"`) || p.at(`'`)) {
				p.text(strings.ToLower(w))
			}
			return
		}
		r, n := utf8.DecodeRuneInString(p.s[p.i:])
		if strings.ContainsRune("“”‘’", r) {
			p.failAt(p.line, "invalid character '%c' (U+%04X)", r, r)
		}
		p.i += n
		p.colon = c == ':' && len(p.open) == 0
		p.colons = p.colons || p.colon
	}
}

func (p *pyReader) close(c byte) {
	if len(p.open) == 0 {
		p.failAt(p.line, "unmatched '%c'", c)
	}
	if b := p.open[len(p.open)-1]; b.c != closers[c] {
		on := ""
		if b.line != p.line {
			on = fmt.Sprintf(" on line %d", b.line)
		}
		p.failAt(p.line, "closing parenthesis '%c' does not match opening parenthesis '%c'%s", c, b.c, on)
	}
	p.open = p.open[:len(p.open)-1]
	p.i++
}

// text reads a string from its quote on.
func (p *pyReader) text(prefix string) {
	start, quote := p.line, p.s[p.i:p.i+1]
	kind := "string"
	if strings.ContainsAny(prefix, "ft") {
		kind = prefix[strings.IndexAny(prefix, "ft"):][:1] + "-string"
	}
	if p.at(strings.Repeat(quote, 3)) {
		quote = strings.Repeat(quote, 3)
	}
	p.i += len(quote)
	for !p.at(quote) {
		switch {
		case p.i >= len(p.s) && len(quote) == 3:
			last := p.line
			if strings.HasSuffix(p.s, "\n") {
				last--
			}
			p.failAt(start, "unterminated triple-quoted %s literal (detected at line %d)", kind, max(start, last))
		case p.i >= len(p.s) || p.at("\n") && len(quote) == 1:
			p.failAt(start, "unterminated %s literal (detected at line %d)", kind, p.line)
		case kind != "string" && p.at("}") && !p.at("}}"):
			p.failAt(p.line, "%s: single '}' is not allowed", kind)
		case kind != "string" && (p.at("{{") || p.at("}}")):
			p.i += 2
		case kind != "string" && p.at("{"):
			p.field(kind, quote)
		case p.at("\n"):
			p.i++
			p.line++
		case p.at(`\`):
			p.i++
			if kind != "string" && !strings.Contains(prefix, "r") && p.at("N{") {
				if n := strings.IndexByte(p.s[p.i:], '}'); n > 0 {
					p.i += n + 1
					continue
				}
			}
			if p.at("\n") {
				p.line++
			}
			if p.i < len(p.s) && !(kind != "string" && (p.at("{") || p.at("}"))) {
				p.i++
			}
		default:
			p.i++
		}
	}
	p.i += len(quote)
}

// field reads what an f-string has in curly brackets: an expression, and maybe how to format it.
func (p *pyReader) field(kind, quote string) {
	depth := len(p.open)
	p.open = append(p.open, bracket{'{', p.line})
	p.i++
	for p.i < len(p.s) {
		switch inner := len(p.open) - depth; {
		case inner == 1 && p.at("}"):
			p.close('}')
			return
		case inner == 1 && len(quote) == 1 && p.at(quote) && p.lastOnLine(quote): // else it's a string in the string
			p.failAt(p.line, "%s: expecting '}'", kind)
		case inner == 1 && p.at(":"):
			p.i++
			p.format(kind, quote)
			return
		default:
			p.token()
		}
	}
	p.failAt(p.open[len(p.open)-1].line, "'%c' was never closed", p.open[len(p.open)-1].c)
}

func (p *pyReader) lastOnLine(quote string) bool {
	rest, _, _ := strings.Cut(p.s[p.i+1:], "\n")
	return !strings.Contains(rest, quote)
}

func (p *pyReader) format(kind, quote string) {
	for !p.at("}") {
		switch {
		case p.i >= len(p.s) || p.at(quote) || p.at("\n") && len(quote) == 1:
			p.failAt(p.line, "%s: expecting '}', or format specs", kind)
		case p.at("{"):
			p.field(kind, quote)
		case p.at("\n"):
			p.i++
			p.line++
		default:
			p.i++
		}
	}
	p.close('}')
}
