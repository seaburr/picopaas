// Package cli is the picopaas command line: a thin client of the platform's HTTP API. Its output, exit codes and requests
// match cli/picopaas.py, which parity/run.sh checks.
package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/seaburr/picopaas/cli/internal/argparse"
	"github.com/seaburr/picopaas/cli/internal/py"
)

type cli struct {
	in       *os.File
	out, err io.Writer
	ctx      context.Context
	http     *http.Client // for the platform's API; storage links get a client of their own
	base     string
	token    string
	version  string
	project  string // slug, name or id
	verbose  bool

	timeout              time.Duration // for connecting, and for each read and write
	poll, kaisenPoll     time.Duration // between checks
	exportWait, runGrace time.Duration
	isTerminal           func(*os.File) bool
}

func newCLI(version string, in *os.File, out, err io.Writer) *cli {
	return &cli{
		in: in, out: out, err: err, ctx: context.Background(), version: version,
		timeout: 30 * time.Second, poll: 3 * time.Second, kaisenPoll: 5 * time.Second,
		exportWait: 20 * time.Minute, runGrace: 2 * time.Minute,
		isTerminal: func(f *os.File) bool { return term.IsTerminal(int(f.Fd())) },
	}
}

// Main runs one command and returns the exit code.
func Main(version string, argv []string, in *os.File, out, err io.Writer) int {
	return newCLI(version, in, out, err).main(argv)
}

func (c *cli) main(argv []string) (code int) {
	if len(argv) > 0 && argv[0] == "--version" { // not in the parser: the Python version has no such option
		c.print("picopaas %s", c.version)
		return 0
	}
	a, exit := newParser().Parse(argv, c.columns())
	if exit != nil {
		fmt.Fprint(c.out, exit.Stdout)
		fmt.Fprint(c.err, exit.Stderr)
		return exit.Code
	}
	defer func() {
		switch bad := recover().(type) {
		case nil:
		case failure:
			fmt.Fprintf(c.err, "error: %s\n", string(bad))
			code = 1
		default:
			panic(bad)
		}
	}()
	c.verbose = a["verbose"].(bool)
	c.project, _ = a["project"].(string)
	c.project = cmp.Or(c.project, os.Getenv("PICOPAAS_PROJECT"))
	c.connect()
	return a["run"].(command)(c, args(a))
}

// columns is the width of the terminal, which help and usage texts are wrapped to.
func (c *cli) columns() int {
	if n, _ := strconv.Atoi(os.Getenv("COLUMNS")); n > 0 {
		return n
	}
	if n, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil && n > 0 {
		return n
	}
	return 80
}

// A failure ends the command with a message and exit code 1. It's a panic that main recovers: every command is a straight
// line of steps, each of which can only go on or stop the program.
type failure string

func fail(format string, a ...any) { panic(failure(fmt.Sprintf(format, a...))) }

func (c *cli) print(format string, a ...any) { fmt.Fprintf(c.out, format+"\n", a...) }
func (c *cli) note(format string, a ...any)  { fmt.Fprintf(c.err, format+"\n", a...) }

// args are the parsed arguments.
type args argparse.Values

func (a args) str(name string) string    { s, _ := a[name].(string); return s }
func (a args) on(name string) bool       { b, _ := a[name].(bool); return b }
func (a args) list(name string) []string { l, _ := a[name].([]string); return l }

// int returns an integer argument, or "" if it wasn't given.
func (a args) int(name string) py.Int { n, _ := a[name].(py.Int); return n }

// obj is a JSON object from the server. need stops the command when a key is missing; opt reads a missing key as null.
type obj py.Obj

func (o obj) need(key string) any {
	v, ok := py.Obj(o).Get(key)
	if !ok {
		fail("PicoPaaS sent an answer that this command can't read (it has no %q). Check PICOPAAS_URL.", key)
	}
	return v
}

func (o obj) opt(key string) any { v, _ := py.Obj(o).Get(key); return v }

func (o obj) str(key string) string    { return py.Str(o.need(key)) }
func (o obj) has(key string) bool      { return truthy(o.opt(key)) }
func (o obj) obj(key string) obj       { return asObj(o.opt(key)) }
func (o obj) list(key string) []obj    { return asList(o.opt(key)) }
func (o obj) mb(key string) string     { return mb(o.need(key)) }
func (o obj) is(key, text string) bool { return o.need(key) == text }

// or is the text of a key, or other if the key is missing, null or empty.
func (o obj) or(key, other string) string {
	if o.has(key) {
		return o.str(key)
	}
	return other
}

// strs is a list as text.
func (o obj) strs(key string) []string {
	var out []string
	list, _ := o.opt(key).([]any)
	for _, v := range list {
		out = append(out, py.Str(v))
	}
	return out
}

func badAnswer() { fail("PicoPaaS sent an answer that this command can't read. Check PICOPAAS_URL.") }

// asObj reads null as an empty object.
func asObj(v any) obj {
	o, ok := v.(py.Obj)
	if !ok && v != nil {
		badAnswer()
	}
	return obj(o)
}

func asList(v any) []obj {
	list, ok := v.([]any)
	if !ok && v != nil {
		badAnswer()
	}
	out := make([]obj, len(list))
	for i, x := range list {
		if out[i], ok = x.(obj); !ok {
			o, isObj := x.(py.Obj)
			if !isObj {
				badAnswer()
			}
			out[i] = obj(o)
		}
	}
	return out
}

// truthy is Python's bool(v).
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case py.Int:
		return v != "0"
	case py.Float:
		return v != 0
	case []any:
		return len(v) > 0
	}
	return len(v.(py.Obj)) > 0
}

func number(v any) float64 {
	switch v := v.(type) {
	case py.Int:
		f, _ := strconv.ParseFloat(string(v), 64)
		return f
	case py.Float:
		return float64(v)
	}
	badAnswer()
	return 0
}

func mb(v any) string { return fmt.Sprintf("%.1f", number(v)/1024/1024) }

// word is what the web UI calls a status; the API keeps the raw values.
func word(status string) string {
	switch status {
	case "error":
		return "failed"
	case "pending":
		return "queued"
	}
	return status
}

func retryText(at string) string {
	t, ok := py.ParseTime(at)
	if !ok {
		return at
	}
	secs := int(time.Until(t).Seconds())
	if secs <= 0 {
		return "any moment now"
	}
	if mins := (secs + 59) / 60; mins > 1 {
		return fmt.Sprintf("in about %d min", mins)
	}
	return "in under a minute"
}

func ago(at string) string {
	t, ok := py.ParseTime(at)
	if !ok {
		return at
	}
	switch secs := int(time.Since(t).Seconds()); {
	case secs < 60:
		return "just now"
	case secs < 3600:
		return fmt.Sprintf("%d min ago", secs/60)
	default:
		return fmt.Sprintf("%d h ago", secs/3600)
	}
}

// table prints rows in columns.
func (c *cli) table(rows [][]string) {
	widths := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, v := range r {
			widths[i] = max(widths[i], utf8.RuneCountInString(v))
		}
	}
	for _, r := range rows {
		line := ""
		for i, v := range r {
			line += fmt.Sprintf("%-*s  ", widths[i], v)
		}
		c.print("%s", strings.TrimRightFunc(line, unicode.IsSpace))
	}
}

// readText reads UTF-8 text.
func readText(f io.Reader) (string, error) {
	b, err := io.ReadAll(f)
	if err == nil && !utf8.Valid(b) {
		err = errors.New("it isn't UTF-8 text")
	}
	return string(b), err
}

// readTextFile reads a text file the way Python does, with every line break as \n.
func readTextFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	text, err := readText(f)
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text), err
}

// reason is why a file operation failed, without the path.
func reason(err error) string {
	var no syscall.Errno
	if errors.As(err, &no) {
		return no.Error()
	}
	return err.Error()
}

func capital(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// baseName is the part after the last slash, so a name from the server can't point outside the current directory.
func baseName(path string) string {
	separators := "/"
	if runtime.GOOS == "windows" {
		separators = `/\:`
	}
	return path[strings.LastIndexAny(path, separators)+1:]
}

// sleepFor waits, and returns false if Ctrl-C ended a watch.
func (c *cli) sleepFor(d time.Duration) bool {
	select {
	case <-time.After(d):
		return c.ctx.Err() == nil
	case <-c.ctx.Done():
		return false
	}
}

// catchInterrupt makes Ctrl-C cancel c.ctx instead of ending the program.
func (c *cli) catchInterrupt() (stop func()) {
	old := c.ctx
	ctx, cancel := signal.NotifyContext(old, os.Interrupt)
	c.ctx = ctx
	return func() { cancel(); c.ctx = old }
}
