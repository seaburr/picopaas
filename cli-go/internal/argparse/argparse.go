// Package argparse is the part of Python's argparse that the picopaas command line uses: the same rules for what an
// argument means, and the same usage, help and error text (Python 3.15's, without its colors).
package argparse

import (
	"math/big"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/seaburr/picopaas/cli/internal/py"
)

// How many arguments an Action takes.
type Nargs int

const (
	One      Nargs = iota
	None           // a flag
	Optional       // "?"
	Command        // a word and everything after it, or everything after "--"; may be missing
	commands       // a subcommand and everything after it
)

type Kind int

const (
	Store Kind = iota
	True
	Append
	OnOff // --x and --no-x
	help
	parsers
)

type Action struct {
	Flags    []string // none for a positional
	Dest     string   // default: the first long flag, or the only one
	Kind     Kind
	Nargs    Nargs
	Int      bool // the value must be an integer
	Required bool
	Default  any
	Unset    bool // leave Dest out of the result unless the flag is given
	Metavar  string
	Help     string

	subs []*Parser
}

// A Group is a set of flags that exclude each other.
type Group struct {
	Required bool
	actions  []*Action
}

type Parser struct {
	Prog                string
	Description, Epilog string // shown as they are, without wrapping
	Run                 any    // returned as Values["run"] when this parser is the innermost one

	name, help string
	actions    []*Action
	groups     []*Group
	cmds       *Action
}

// Values are the results by Dest: string, bool, Int, []string, or nil for an option that wasn't given.
type Values map[string]any

// Int is an integer in Python's str() form; it has no size limit.
type Int = py.Int

// Exit means the program should print the text and stop: --help, or a mistake in the arguments.
type Exit struct {
	Code           int
	Stdout, Stderr string
}

func (e *Exit) Error() string { return e.Stdout + e.Stderr }

func New(prog, description string) *Parser {
	p := &Parser{Prog: prog, Description: description}
	p.Add(Action{Flags: []string{"-h", "--help"}, Kind: help, Nargs: None, Unset: true, Help: "show this help message and exit"})
	return p
}

func (p *Parser) Add(a Action) *Action {
	switch {
	case len(a.Flags) == 0:
		a.Required = a.Nargs == One || a.Nargs == commands
	case a.Dest == "":
		long := a.Flags[len(a.Flags)-1]
		a.Dest = strings.ReplaceAll(strings.TrimLeft(long, "-"), "-", "_")
	}
	if a.Kind == True || a.Kind == OnOff {
		a.Nargs = None
	}
	if a.Kind == True {
		a.Default = false
	}
	if a.Kind == OnOff {
		a.Flags = append(a.Flags, "--no-"+strings.TrimPrefix(a.Flags[0], "--"))
	}
	p.actions = append(p.actions, &a)
	return &a
}

// Exclusive adds flags of which at most one may be given.
func (p *Parser) Exclusive(required bool, actions ...Action) {
	g := &Group{Required: required}
	for _, a := range actions {
		g.actions = append(g.actions, p.Add(a))
	}
	p.groups = append(p.groups, g)
}

// Commands makes the next argument a subcommand, whose name is stored in dest.
func (p *Parser) Commands(dest string) {
	p.cmds = p.Add(Action{Dest: dest, Kind: parsers, Nargs: commands})
}

// Command adds a subcommand.
func (p *Parser) Command(name, help string, run any) *Parser {
	sub := New(p.Prog+" "+name, "")
	sub.name, sub.help, sub.Run = name, help, run
	p.cmds.subs = append(p.cmds.subs, sub)
	return sub
}

// Subs are the subcommands, in the order they were added.
func (p *Parser) Subs() []*Parser {
	if p.cmds == nil {
		return nil
	}
	return p.cmds.subs
}

func (p *Parser) Parse(args []string, width int) (Values, *Exit) {
	v, extras, bad := p.parseKnown(args, width)
	if bad == nil && len(extras) > 0 {
		return nil, p.fail(width, "unrecognized arguments: "+strings.Join(extras, " "))
	}
	return v, bad
}

func (p *Parser) fail(width int, msg string) *Exit {
	return &Exit{Code: 2, Stderr: p.Usage(width) + p.Prog + ": error: " + msg + "\n"}
}

// name is what error messages call an argument.
func (a *Action) name() string {
	switch {
	case len(a.Flags) > 0:
		return strings.Join(a.Flags, "/")
	case a.Metavar != "":
		return a.Metavar
	}
	return a.Dest
}

// match is one way to read an argument that starts with "-".
type match struct {
	action *Action // nil: no such option
	flag   string
	sep    string
	value  *string // the part after "=", or after a short flag
}

type run struct {
	*Parser
	width       int
	args        []string
	kinds       string // one letter per argument: O option, A argument, - the "--"
	options     map[int][]match
	positionals []*Action
	values      Values
	extras      []string
	nested      []string // the subcommand's extras
	seen, given map[*Action]bool
}

func (p *Parser) parseKnown(args []string, width int) (Values, []string, *Exit) {
	r := &run{Parser: p, width: width, args: args, options: map[int][]match{}, values: Values{}, seen: map[*Action]bool{}, given: map[*Action]bool{}}
	for _, a := range p.actions {
		if !a.Unset {
			r.values[a.Dest] = a.Default
		}
		if len(a.Flags) == 0 {
			r.positionals = append(r.positionals, a)
		}
	}
	if p.Run != nil {
		r.values["run"] = p.Run
	}
	last := -1
	for i, s := range args {
		if s == "--" {
			r.kinds += "-" + strings.Repeat("A", len(args)-i-1)
			break
		}
		if m := p.readOption(s); m != nil {
			r.options[i], last = m, i
			r.kinds += "O"
		} else {
			r.kinds += "A"
		}
	}
	bad := r.loop(last)
	if bad == nil {
		bad = r.checkRequired()
	}
	if bad != nil {
		return nil, nil, bad
	}
	return r.values, append(r.extras, r.nested...), nil
}

var negative = regexp.MustCompile(`^-\.?\d`)

// readOption lists the ways to read s as an option; nil means it's an ordinary argument.
func (p *Parser) readOption(s string) []match {
	if len(s) < 2 || s[0] != '-' {
		return nil
	}
	if a := p.byFlag(s); a != nil {
		return []match{{action: a, flag: s}}
	}
	name, value, eq := strings.Cut(s, "=")
	var after *string
	sep := ""
	if eq {
		after, sep = &value, "="
		if a := p.byFlag(name); a != nil {
			return []match{{a, name, sep, after}}
		}
	}
	var found []match
	for _, a := range p.actions {
		for _, f := range a.Flags {
			if s[1] != '-' && f == s[:2] {
				rest := s[2:]
				found = append(found, match{a, f, "", &rest})
			} else if strings.HasPrefix(f, name) {
				found = append(found, match{a, f, sep, after})
			}
		}
	}
	if found != nil {
		return found
	}
	if negative.MatchString(s) || strings.Contains(s, " ") {
		return nil
	}
	return []match{{flag: s}}
}

func (p *Parser) byFlag(flag string) *Action {
	for _, a := range p.actions {
		if slices.Contains(a.Flags, flag) {
			return a
		}
	}
	return nil
}

// loop takes positionals and options in turn until the last option, then the remaining positionals.
func (r *run) loop(last int) *Exit {
	i := 0
	for i <= last {
		next := i
		for r.options[next] == nil {
			next++
		}
		if i != next {
			end, bad := r.takePositionals(i)
			if bad != nil {
				return bad
			}
			if end > i {
				i = end
				continue
			}
		}
		if r.options[i] == nil {
			r.extras = append(r.extras, r.args[i:next]...)
			i = next
		}
		var bad *Exit
		if i, bad = r.takeOption(i); bad != nil {
			return bad
		}
	}
	end, bad := r.takePositionals(i)
	if bad == nil {
		r.extras = append(r.extras, r.args[end:]...)
	}
	return bad
}

func (r *run) takeOption(i int) (int, *Exit) {
	found := r.options[i]
	if len(found) > 1 {
		flags := make([]string, len(found))
		for n, m := range found {
			flags[n] = m.flag
		}
		return 0, r.fail(r.width, "ambiguous option: "+r.args[i]+" could match "+strings.Join(flags, ", "))
	}
	m := found[0]
	if m.action == nil {
		r.extras = append(r.extras, r.args[i])
		return i + 1, nil
	}
	type taken struct {
		a    *Action
		args []string
		flag string
	}
	var todo []taken
	stop := i + 1
	for m.action.Nargs == None && m.value != nil { // -vh is -v -h
		if m.flag[1] == '-' || *m.value == "" || m.sep != "" || (*m.value)[0] == '-' {
			return 0, r.argError(m.action, "ignored explicit argument "+py.Repr(*m.value))
		}
		todo = append(todo, taken{m.action, nil, m.flag})
		_, n := utf8.DecodeRuneInString(*m.value)
		first, rest := (*m.value)[:n], (*m.value)[n:]
		a := r.byFlag("-" + first)
		if a == nil {
			r.extras = append(r.extras, "-"+*m.value)
			m.action = nil
			break
		}
		m = match{action: a, flag: "-" + first}
		if v, ok := strings.CutPrefix(rest, "="); ok {
			m.sep, m.value = "=", &v
		} else if rest != "" {
			m.value = &rest
		}
	}
	switch {
	case m.action == nil:
	case m.action.Nargs == None:
		todo = append(todo, taken{m.action, nil, m.flag})
	case m.value != nil:
		todo = append(todo, taken{m.action, []string{*m.value}, m.flag})
	case strings.HasPrefix(r.kinds[stop:], "A"):
		todo = append(todo, taken{m.action, r.args[stop : stop+1], m.flag})
		stop++
	default:
		return 0, r.argError(m.action, "expected one argument")
	}
	for _, t := range todo {
		if bad := r.take(t.a, t.args, t.flag); bad != nil {
			return 0, bad
		}
	}
	return stop, nil
}

func (r *run) argError(a *Action, msg string) *Exit {
	return r.fail(r.width, "argument "+a.name()+": "+msg)
}

// What a positional may take, as a pattern over run.kinds.
var patterns = map[Nargs]string{One: "(-*A-*)", Optional: "(-*A?-*)", Command: "(-*A[-AO]*)", commands: "(-*A[-AO]*)"}

// share splits the arguments in kinds over as many of the positionals as fit.
func share(positionals []*Action, kinds string) []int {
	for n := len(positionals); n > 0; n-- {
		pattern := "^"
		for _, a := range positionals[:n] {
			pattern += patterns[a.Nargs]
		}
		m := regexp.MustCompile(pattern).FindStringSubmatch(kinds)
		if m == nil {
			continue
		}
		counts := make([]int, n)
		for i, g := range m[1:] {
			counts[i] = len(g)
		}
		if len(m[0]) < len(kinds) && kinds[len(m[0])] == 'O' { // an optional one may still get its value after the option
			for len(counts) > 0 && counts[len(counts)-1] == 0 {
				counts = counts[:len(counts)-1]
			}
		}
		return counts
	}
	return nil
}

func (r *run) takePositionals(i int) (int, *Exit) {
	counts := share(r.positionals, r.kinds[i:])
	now := r.positionals[:len(counts)]
	r.positionals = r.positionals[len(counts):]
	for n, a := range now {
		args := slices.Clone(r.args[i : i+counts[n]])
		dash := strings.IndexByte(r.kinds[i:i+counts[n]], '-')
		if (a.Nargs == commands || a.Nargs == Command) && dash != 0 { // a later "--" is the command's own
			dash = -1
		}
		if dash >= 0 {
			args = slices.Delete(args, dash, dash+1)
		}
		i += counts[n]
		if bad := r.take(a, args, ""); bad != nil {
			return 0, bad
		}
	}
	return i, nil
}

func (r *run) take(a *Action, args []string, flag string) *Exit {
	r.seen[a] = true
	var v any
	switch {
	case a.Nargs == commands:
		if bad := r.checkCommand(a, args[0]); bad != nil {
			return bad
		}
	case a.Nargs == Command:
		v = args
	case len(args) == 1 && a.Int:
		n, ok := ParseInt(args[0])
		if !ok {
			return r.argError(a, "invalid int value: "+py.Repr(args[0]))
		}
		v = n
	case len(args) == 1:
		v = args[0]
	}
	if flag != "" || len(args) > 0 {
		r.given[a] = true
		for _, g := range r.groups {
			for _, other := range g.actions {
				if other != a && r.given[other] && slices.Contains(g.actions, a) {
					return r.argError(a, "not allowed with argument "+other.name())
				}
			}
		}
	}
	switch a.Kind {
	case Store:
		r.values[a.Dest] = v
	case True:
		r.values[a.Dest] = true
	case OnOff:
		r.values[a.Dest] = flag == a.Flags[0]
	case Append:
		old, _ := r.values[a.Dest].([]string)
		r.values[a.Dest] = append(slices.Clone(old), args[0])
	case help:
		return &Exit{Stdout: r.Help(r.width)}
	case parsers:
		r.values[a.Dest] = args[0]
		i := slices.IndexFunc(a.subs, func(p *Parser) bool { return p.name == args[0] })
		v, extras, bad := a.subs[i].parseKnown(args[1:], r.width)
		if bad != nil {
			return bad
		}
		for k, x := range v {
			r.values[k] = x
		}
		r.nested = append(r.nested, extras...)
	}
	return nil
}

func (r *run) checkCommand(a *Action, name string) *Exit {
	names, quoted := []string{}, []string{}
	for _, s := range a.subs {
		if s.name == name {
			return nil
		}
		names, quoted = append(names, s.name), append(quoted, py.Repr(s.name))
	}
	msg := "invalid choice: " + py.Repr(name)
	if c := closest(name, names); c != "" {
		msg += ", maybe you meant " + py.Repr(c) + "?"
	}
	return r.argError(a, msg+" (choose from "+strings.Join(quoted, ", ")+")")
}

func (r *run) checkRequired() *Exit {
	var missing []string
	for _, a := range r.actions {
		if a.Required && !r.seen[a] {
			missing = append(missing, a.name())
		}
	}
	if missing != nil {
		return r.fail(r.width, "the following arguments are required: "+strings.Join(missing, ", "))
	}
	for _, g := range r.groups {
		if g.Required && !slices.ContainsFunc(g.actions, func(a *Action) bool { return r.given[a] }) {
			names := make([]string, len(g.actions))
			for i, a := range g.actions {
				names[i] = a.name()
			}
			return r.fail(r.width, "one of the arguments "+strings.Join(names, " ")+" is required")
		}
	}
	return nil
}

var integer = regexp.MustCompile(`^[+-]?[0-9]+(_[0-9]+)*$`)

// ParseInt reads what Python's int() reads: spaces around it, a sign and single underscores are fine.
func ParseInt(s string) (Int, bool) {
	s = strings.TrimFunc(s, unicode.IsSpace)
	if !integer.MatchString(s) || len(s) > 4300 {
		return "", false
	}
	n, _ := new(big.Int).SetString(strings.ReplaceAll(s, "_", ""), 10)
	return Int(n.String()), true
}
