package store_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/store"
	"github.com/seaburr/picopaas/server/internal/store/storetest"
)

// SQL injection needs a query with someone's text in it. The compiler refuses those (see literal in query.go); this
// checks that it still does, and that nothing goes around it.
func TestQueriesAreConstant(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("the compiler refuses", func(t *testing.T) {
		for name, c := range map[string]struct {
			code string
			ok   bool
		}{
			"a constant":            {`db.ExecContext(ctx, "DELETE FROM x WHERE a = ?", name)`, true},
			"a constant and In":     {`in, args := store.In([]string{name}); db.ExecContext(ctx, "DELETE FROM x WHERE a IN "+in, args...)`, true},
			"a joined string":       {`db.ExecContext(ctx, "DELETE FROM x WHERE a = '"+name+"'")`, false},
			"Sprintf":               {`db.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s", name))`, false},
			"a string, Query":       {`db.QueryContext(ctx, name)`, false},
			"a string, QueryRow":    {`db.QueryRowContext(ctx, name)`, false},
			"a string, transaction": {`db.Tx(ctx, func(tx *store.Tx) error { _, err := tx.ExecContext(ctx, name); return err })`, false},
			"a string, Count":       {`store.Count(ctx, db, name)`, false},
			"a string, Projects":    {`store.Projects(ctx, db, "WHERE p.name = "+name)`, false},
			"a string, Users":       {`db.Users(ctx, name)`, false},
			"a string in steps":     {`q := store.SQL("DELETE FROM x "); q += name; db.ExecContext(ctx, q)`, false},
			"a conversion":          {`db.ExecContext(ctx, store.literal(name))`, false},
		} {
			dir := t.TempDir()
			file, overlay := filepath.Join(dir, "x.go"), filepath.Join(dir, "overlay.json")
			src := "package probe\n\nimport (\n\t\"context\"\n\t\"fmt\"\n\n\t\"github.com/seaburr/picopaas/server/internal/store\"\n)\n\nvar _ = fmt.Sprint\n\n" +
				"func probe(ctx context.Context, db *store.DB, name string) { " + c.code + " }\n"
			replace, _ := json.Marshal(map[string]any{"Replace": map[string]string{filepath.Join(root, "internal/probe/x.go"): file}})
			if os.WriteFile(file, []byte(src), 0o600) != nil || os.WriteFile(overlay, replace, 0o600) != nil {
				t.Fatal("can't write the probe")
			}
			cmd := exec.Command("go", "build", "-overlay", overlay, "./internal/probe")
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			if c.ok && err != nil {
				t.Errorf("%s doesn't compile: %s", name, out)
			}
			if !c.ok && (err == nil || !strings.Contains(string(out), "literal")) {
				t.Errorf("%s: want a refusal about literal, got %v: %s", name, err, out)
			}
		}
	})

	// In the store package itself a conversion is possible, so each one is counted here and read in review.
	conversions := 0
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/storetest/") {
			return err
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		inStore, inAdmin := filepath.Base(filepath.Dir(path)) == "store", filepath.Base(filepath.Dir(path)) == "dbadmin"
		if inAdmin {
			passwordsOnly(t, fset, f)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				if inStore && fn.Name == "literal" {
					conversions++
				}
			case *ast.SelectorExpr:
				pkg, _ := fn.X.(*ast.Ident)
				if fn.Sel.Name == "RawForTests" || pkg != nil && pkg.Name == "sql" && strings.HasPrefix(fn.Sel.Name, "Open") && !inStore && !inAdmin {
					t.Errorf("%s goes around the query type", fset.Position(call.Pos()))
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if conversions != 2 {
		t.Errorf("%d conversions to literal in the store package, want the 2 in In and CountBy", conversions)
	}
}

// passwordsOnly checks package dbadmin. It manages users and databases, whose names can't be parameters of a statement, so
// it writes them into the text. They come from an app's number. The only text its callers can give it is a password, and
// TestHostilePasswords in that package covers those.
func passwordsOnly(t *testing.T, fset *token.FileSet, f *ast.File) {
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, s := range g.Specs {
			spec, ok := s.(*ast.TypeSpec)
			if !ok || spec.Name.Name != "Admin" {
				continue
			}
			for _, m := range spec.Type.(*ast.InterfaceType).Methods.List {
				for _, p := range m.Type.(*ast.FuncType).Params.List {
					kind, ok := p.Type.(*ast.Ident)
					for _, name := range p.Names {
						if ok && kind.Name != "int64" && kind.Name != "bool" && !(kind.Name == "string" && name.Name == "password") {
							t.Errorf("%s: %s %s could end up in a statement", fset.Position(p.Pos()), name.Name, kind.Name)
						}
					}
				}
			}
		}
	}
}

// Whatever a value holds, it is stored as it is, found again by itself, and nothing else changes.
func FuzzStoredValue(f *testing.F) {
	db := open(f, storetest.New(f))
	ctx := f.Context()
	for _, s := range []string{"", "it's", `"`, "`", "?", "$1", "\\", "\\'", "%", "x'; DROP TABLE users; --", "' OR '1'='1", "\x1a", "é☃👍", "/*", "a\nb"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if !storable(s) {
			t.Skip()
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM platform_settings"); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"fuzz", "other"} {
			if _, err := db.ExecContext(ctx, "INSERT INTO platform_settings (`key`, value, updated_at) VALUES (?, ?, ?)", k, s, store.Now()); err != nil {
				t.Fatal(err)
			}
		}
		var got string
		if err := db.QueryRowContext(ctx, "SELECT value FROM platform_settings WHERE `key` = ? AND value = ?", "fuzz", s).Scan(&got); err != nil || got != s {
			t.Fatalf("stored %q, read %q, %v", s, got, err)
		}
		if n, err := store.Count(ctx, db, "SELECT COUNT(*) FROM platform_settings WHERE `key` = ? AND value = ?", "nope", s); err != nil || n != 0 {
			t.Fatalf("%q matched %d rows it must not, %v", s, n, err)
		}
	})
}

// storable: text columns hold any valid text, but PostgreSQL's can't hold a NUL.
func storable(s string) bool {
	return utf8.ValidString(s) && !strings.Contains(s, "\x00") && len(s) < 1000
}
