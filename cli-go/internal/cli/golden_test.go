package cli

import (
	"encoding/json"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/seaburr/picopaas/cli/internal/argparse"
	"github.com/seaburr/picopaas/cli/internal/py"
)

// golden.json is what the Python command line says; parity/gen_golden.py writes it. GOLDEN names another file.
func golden(t *testing.T) (g struct {
	Help []struct {
		Prog, Help, Usage string
		Width             int
	}
	Parse []struct {
		Argv              []string
		Help, Error, Prog string
		Values            map[string]any
	}
	Times []struct {
		Text string
		Unix *int64
	}
	Texts  []struct{ Text, Repr, Shell, JSON string }
	Values []struct{ Value, Str, Indented string }
}) {
	path := os.Getenv("GOLDEN")
	if path == "" {
		path = "../../testdata/golden.json"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func findParser(p *argparse.Parser, prog string) *argparse.Parser {
	if p.Prog == prog {
		return p
	}
	for _, sub := range p.Subs() {
		if found := findParser(sub, prog); found != nil {
			return found
		}
	}
	return nil
}

func TestHelpMatchesPython(t *testing.T) {
	g := golden(t)
	if len(g.Help) < 70 {
		t.Fatalf("only %d help texts", len(g.Help))
	}
	for _, h := range g.Help {
		p := findParser(newParser(), h.Prog)
		if p == nil {
			t.Errorf("no %s", h.Prog)
			continue
		}
		if got := p.Help(h.Width); got != h.Help {
			t.Errorf("%s at %d:\n%s\nwant:\n%s", h.Prog, h.Width, got, h.Help)
		}
		if got := p.Usage(h.Width); got != h.Usage {
			t.Errorf("%s usage at %d:\n%s\nwant:\n%s", h.Prog, h.Width, got, h.Usage)
		}
	}
}

// goName turns cmd_storage_delete into storageDelete, with the names that differ.
func goName(python string) string {
	other := map[string]string{"cmd_delete": "deleteApp", "cmd_admin_backup_restore": "adminRestore", "cmd_cron_ls": "cronList",
		"cmd_cron_rm": "cronRemove", "cmd_kaisen_ls": "kaisenList"}
	if n := other[python]; n != "" {
		return n
	}
	words := strings.Split(strings.TrimPrefix(python, "cmd_"), "_")
	for i, w := range words[1:] {
		words[i+1] = capital(w)
	}
	return strings.Join(words, "")
}

func TestArgumentsMatchPython(t *testing.T) {
	cases := golden(t).Parse
	if len(cases) < 500 {
		t.Fatalf("only %d command lines", len(cases))
	}
	for _, c := range cases {
		v, exit := newParser().Parse(c.Argv, 80)
		switch {
		case c.Help != "":
			if exit == nil || exit.Code != 0 || !strings.HasPrefix(exit.Stdout, c.Help+"\n") {
				t.Errorf("%q: %v, want help %s", c.Argv, exit, c.Help)
			}
		case c.Error != "":
			want := "picopaas" + c.Prog + ": error: " + c.Error
			if exit == nil || exit.Code != 2 || !strings.HasSuffix(exit.Stderr, "\n"+want) || !strings.HasPrefix(exit.Stderr, "usage: picopaas"+c.Prog+" ") {
				t.Errorf("%q: %v, want %s", c.Argv, exit, want)
			}
		case exit != nil:
			t.Errorf("%q: %v, want %v", c.Argv, exit, c.Values)
		default:
			got := map[string]any{}
			for k, x := range v {
				switch x := x.(type) {
				case py.Int:
					got[k] = "int:" + string(x)
				case []string:
					list := make([]any, len(x))
					for i, s := range x {
						list[i] = s
					}
					got[k] = list
				case command:
					name := runtime.FuncForPC(reflect.ValueOf(x).Pointer()).Name()
					got[k] = name[strings.LastIndex(name, ".")+1:]
				default:
					got[k] = x
				}
			}
			c.Values["run"] = goName(c.Values["run"].(string))
			if !reflect.DeepEqual(got, c.Values) {
				t.Errorf("%q:\n got %v\nwant %v", c.Argv, got, c.Values)
			}
		}
	}
}

func TestTextMatchesPython(t *testing.T) {
	g := golden(t)
	for _, c := range g.Times {
		at, ok := py.ParseTime(c.Text)
		if ok != (c.Unix != nil) || ok && at.Unix() != *c.Unix {
			t.Errorf("time %q: %v %v", c.Text, at, ok)
		}
	}
	for _, c := range g.Texts {
		if r, s, j := py.Repr(c.Text), py.ShellQuote(c.Text), py.JSON(c.Text); r != c.Repr || s != c.Shell || j != c.JSON {
			t.Errorf("%q: %s %s %s, want %s %s %s", c.Text, r, s, j, c.Repr, c.Shell, c.JSON)
		}
	}
	for _, c := range g.Values {
		v, err := py.Decode([]byte(c.Value))
		if err != nil || py.Str(v) != c.Str || py.Indented(v) != c.Indented {
			t.Errorf("%s: %v %s\n%s", c.Value, err, py.Str(v), py.Indented(v))
		}
	}
}
