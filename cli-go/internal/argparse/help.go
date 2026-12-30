package argparse

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

func size(s string) int { return utf8.RuneCountInString(s) }

// metavar is what usage and help call the value of a.
func (a *Action) metavar() string {
	switch {
	case a.Metavar != "":
		return a.Metavar
	case a.subs != nil:
		names := make([]string, len(a.subs))
		for i, s := range a.subs {
			names[i] = s.name
		}
		return "{" + strings.Join(names, ",") + "}"
	case len(a.Flags) > 0:
		return strings.ToUpper(a.Dest)
	}
	return a.Dest
}

func (a *Action) usage() string {
	switch {
	case a.Kind == OnOff:
		return strings.Join(a.Flags, " | ")
	case a.Nargs == None:
		return a.Flags[0]
	case len(a.Flags) > 0:
		return a.Flags[0] + " " + a.metavar()
	case a.Nargs == Optional:
		return "[" + a.metavar() + "]"
	case a.Nargs == Command, a.Nargs == commands:
		return a.metavar() + " ..."
	}
	return a.metavar()
}

// usageParts returns the options and the positionals as usage shows them.
func (p *Parser) usageParts() (options, positionals []string) {
	for _, a := range p.actions {
		if len(a.Flags) == 0 {
			positionals = append(positionals, a.usage())
			continue
		}
		g := slices.IndexFunc(p.groups, func(g *Group) bool { return slices.Contains(g.actions, a) })
		if g < 0 {
			part := a.usage()
			if !a.Required {
				part = "[" + part + "]"
			}
			options = append(options, part)
			continue
		}
		group := p.groups[g]
		if group.actions[0] != a {
			continue // shown with the first of the group
		}
		start, end := "[", "]"
		if group.Required {
			start, end = "(", ")"
		}
		for i, member := range group.actions {
			part, tail := member.usage(), " |"
			if i == 0 {
				part = start + part
			}
			if i == len(group.actions)-1 {
				tail = end
			}
			options = append(options, part+tail)
		}
	}
	return options, positionals
}

// Usage is the "usage: ..." text for a terminal of that many columns.
func (p *Parser) Usage(columns int) string {
	const prefix = "usage: "
	width := columns - 2
	options, positionals := p.usageParts()
	all := append([]string{p.Prog}, append(slices.Clone(options), positionals...)...)
	line := prefix + strings.Join(all, " ")
	if size(line) <= width {
		return line + "\n"
	}
	fill := func(parts []string, indent, used int) []string {
		var lines []string
		var cur []string
		n := used - 1
		for _, part := range parts {
			if n+1+size(part) > width && cur != nil {
				lines = append(lines, strings.Repeat(" ", indent)+strings.Join(cur, " "))
				cur, n = nil, indent-1
			}
			cur = append(cur, part)
			n += size(part) + 1
		}
		if cur != nil {
			lines = append(lines, strings.Repeat(" ", indent)+strings.Join(cur, " "))
		}
		return lines
	}
	var lines []string
	if float64(len(prefix)+size(p.Prog)) <= 0.75*float64(width) { // every parser here has -h, so options isn't empty
		indent := len(prefix) + size(p.Prog) + 1
		lines = fill(append([]string{p.Prog}, options...), indent, len(prefix))
		lines[0] = lines[0][indent:]
		lines = append(lines, fill(positionals, indent, indent)...)
	} else {
		lines = fill(all[1:], len(prefix), len(prefix))
		if len(lines) > 1 {
			lines = append(fill(options, len(prefix), len(prefix)), fill(positionals, len(prefix), len(prefix))...)
		}
		lines = append([]string{p.Prog}, lines...)
	}
	return prefix + strings.Join(lines, "\n") + "\n"
}

type entry struct {
	indent     int
	left, help string
}

func (a *Action) entries() []entry {
	left := a.metavar()
	if len(a.Flags) > 0 {
		left = strings.Join(a.Flags, ", ")
		if a.Nargs != None {
			left += " " + a.metavar()
		}
	}
	out := []entry{{2, left, a.Help}}
	for _, s := range a.subs {
		out = append(out, entry{4, s.name, s.help})
	}
	return out
}

// Help is the full --help text for a terminal of that many columns.
func (p *Parser) Help(columns int) string {
	width := columns - 2
	var positionals, options []entry
	longest := 0
	for _, a := range p.actions {
		for _, e := range a.entries() {
			longest = max(longest, size(e.left)+e.indent)
			if len(a.Flags) == 0 {
				positionals = append(positionals, e)
			} else {
				options = append(options, e)
			}
		}
	}
	column := min(longest+2, 24, max(width-20, 4))
	var b strings.Builder
	b.WriteString(p.Usage(columns))
	if p.Description != "" {
		b.WriteString("\n" + p.Description + "\n")
	}
	section := func(title string, entries []entry) {
		if entries == nil {
			return
		}
		b.WriteString("\n" + title + ":\n")
		for _, e := range entries {
			b.WriteString(strings.Repeat(" ", e.indent) + e.left)
			lines := wrap(e.help, max(width-column, 11))
			if e.help == "" {
				b.WriteString("\n")
				continue
			}
			if room := column - e.indent - 2 - size(e.left); room >= 0 {
				b.WriteString(strings.Repeat(" ", room+2) + lines[0] + "\n")
				lines = lines[1:]
			} else {
				b.WriteString("\n")
			}
			for _, l := range lines {
				b.WriteString(strings.Repeat(" ", column) + l + "\n")
			}
		}
	}
	section("positional arguments", positionals)
	section("options", options)
	if p.Epilog != "" {
		b.WriteString("\n" + p.Epilog + "\n")
	}
	return b.String()
}

func isLetter(r rune) bool { return r == '_' || unicode.IsLetter(r) }
func isWord(r rune) bool   { return isLetter(r) || unicode.IsDigit(r) }

// chunks splits text where Python's textwrap may break a line: at spaces, after the hyphen in hyphen-ated words and
// around dashes--like this.
func chunks(text string) []string {
	s := []rune(text)
	at := func(i int) rune {
		if i < 0 || i >= len(s) {
			return ' '
		}
		return s[i]
	}
	dashes := func(i int) int { // the length of a dash between words at i, or 0
		n := 0
		for at(i+n) == '-' {
			n++
		}
		before := at(i - 1)
		if n < 2 || !isWord(at(i+n)) || !isWord(before) && !strings.ContainsRune(`!"'&.,?`, before) {
			return 0
		}
		return n
	}
	var out []string
	for i := 0; i < len(s); {
		end := i + 1
		if s[i] == ' ' {
			for at(end) == ' ' && end < len(s) {
				end++
			}
		} else if n := dashes(i); n > 0 {
			end = i + n
		} else {
			for ; at(end) != ' ' && dashes(end) == 0; end++ {
				if s[end] != '-' || !isLetter(at(end-1)) || !(isLetter(at(end-2)) || at(end-2) == '-' && isLetter(at(end-3))) {
					continue
				}
				if isLetter(at(end+1)) && (isLetter(at(end+2)) || at(end+2) == '-' && isLetter(at(end+3))) {
					end++
					break
				}
			}
		}
		out = append(out, string(s[i:end]))
		i = end
	}
	return out
}

// wrap is Python's textwrap.wrap.
func wrap(text string, width int) []string {
	todo := chunks(strings.Join(strings.Fields(text), " "))
	var lines []string
	for len(todo) > 0 {
		if todo[0] == " " && lines != nil {
			todo = todo[1:]
			continue
		}
		line, n := []string{}, 0
		for len(todo) > 0 && n+size(todo[0]) <= width {
			line, n = append(line, todo[0]), n+size(todo[0])
			todo = todo[1:]
		}
		if len(todo) > 0 && size(todo[0]) > width && n < width { // a word longer than a whole line
			word := []rune(todo[0])
			end := width - n
			if h := strings.LastIndex(string(word[:end]), "-"); h > 0 && strings.Trim(string(word[:end])[:h], "-") != "" {
				end = size(string(word[:end])[:h]) + 1
			}
			line = append(line, string(word[:end]))
			todo[0] = string(word[end:])
		}
		if len(line) > 0 && line[len(line)-1] == " " {
			line = line[:len(line)-1]
		}
		lines = append(lines, strings.Join(line, ""))
	}
	return lines
}

// closest is difflib.get_close_matches(word, names, 1): the most similar name, or "" if none is at least 60% alike.
func closest(word string, names []string) string {
	best, score := "", 0.0
	b := []rune(word)
	if len(b) > 200 {
		return "" // difflib treats long words differently, and none of them is like a command
	}
	for _, name := range names {
		a := []rune(name)
		r := 2 * float64(common(a, b)) / float64(len(a)+len(b))
		if r >= 0.6 && (r > score || r == score && name > best) {
			best, score = name, r
		}
	}
	return best
}

// common counts the runes in the longest shared piece, and in what is shared to its left and right.
func common(a, b []rune) int {
	bi, bj, n := 0, 0, 0
	for i := range a {
		for j := range b {
			k := 0
			for i+k < len(a) && j+k < len(b) && a[i+k] == b[j+k] {
				k++
			}
			if k > n {
				bi, bj, n = i, j, k
			}
		}
	}
	if n == 0 {
		return 0
	}
	return n + common(a[:bi], b[:bj]) + common(a[bi+n:], b[bj+n:])
}
