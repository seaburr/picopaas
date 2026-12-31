package kaisen

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// A model, a person or an old row wrote what these read. None of it may crash them, and no secret may get through.

func FuzzUnpack(f *testing.F) {
	f.Add(Pack(map[string]string{"a.py": "x", "b/c.txt": ""}))
	f.Add(Pack(map[string]string{"a": "x"})[:9])
	f.Fuzz(func(t *testing.T, b []byte) {
		files, err := Unpack(b)
		if err != nil {
			return
		}
		for p, text := range files {
			if q, err := CleanPath(p); err != nil || q != p || len(text) > maxFile {
				t.Errorf("%q came out: %q, %v", p, q, err)
			}
		}
		again, err := Unpack(Pack(files))
		if err != nil || !maps.Equal(again, files) {
			t.Errorf("%q, then %q, %v", files, again, err)
		}
	})
}

func FuzzCompare(f *testing.F) {
	const secret = "not-the-password"
	f.Add("a\nb\n", "a\nc\n")
	f.Add("a\r\nb\u2028c", "x "+secret)
	f.Add("not-the-pass", "word\n")
	f.Fuzz(func(t *testing.T, a, b string) {
		if !utf8.ValidString(a) || !utf8.ValidString(b) {
			t.Skip() // a database column holds no such text
		}
		d := Compare(map[string]string{"f": a, "old": a}, map[string]string{"f": b, "new": b}, NewMask(secret))
		if !slices.Equal(d.Added, []string{"new"}) || !slices.Equal(d.Removed, []string{"old"}) || (a != b) != (len(d.Changed) == 1) {
			t.Fatalf("%+v", d)
		}
		for _, c := range d.Changed {
			if strings.Contains(c.Diff, secret) || !utf8.ValidString(c.Diff) || len(c.Diff) > diffFile+64 {
				t.Errorf("%q to %q: %q", a, b, c.Diff)
			}
		}
	})
}

func FuzzMask(f *testing.F) {
	const secret = "not-the-password"
	f.Add(secret + secret)
	f.Add("not-the-" + secret + "password")
	f.Add("%6eot-the-password \\u006eot-the-password")
	f.Add("sk-" + "ant-" + "abcdefghij0123456789")
	f.Fuzz(func(t *testing.T, s string) {
		if got := NewMask(secret).Hide(s); strings.Contains(got, secret) {
			t.Errorf("%q became %q", s, got)
		}
		Scan(s, false)
		Scan(s, true)
		ScanToken(s)
	})
}

func FuzzRun(f *testing.F) {
	f.Add(`[{"role":"user","content":"<brief>\nTea\n</brief>"},{"role":"assistant","content":[{"type":"tool_use","id":"q","name":"ask_human","input":{"question":"ok?"}}]}]`, `{"verdict":"ok"}`)
	f.Add(`[{"role":"user","content":[{"type":"tool_result","tool_use_id":{"a":[]},"content":5,"is_error":"x"}],"checkpoint":1}]`, `{"packages":{"verdict":[],"files_changed":{}}}`)
	f.Add(`[null,1,"x",[],{"content":{"a":1}}]`, `[]`)
	f.Fuzz(func(t *testing.T, messages, review string) {
		r := &Run{Kind: "feedback", Status: "done"}
		if r.Messages.Scan(messages) != nil || r.Review.Scan(review) != nil {
			return
		}
		const secret = "not-the-password"
		hide := NewMask(secret)
		b := &Build{Name: "Tea", Brief: "tea", PlanFirst: true}
		r.Messages.View()
		r.Messages.Resets()
		r.Messages.Progress()
		PlanPending(b, r)
		r.Request()
		Continue(b, nil, nil, r.Messages, "auto", "")
		r.ReviewView(hide)
		r.PackagesView(hide)
		for _, l := range hide.Transcript(r.Messages) {
			if strings.Contains(l.Text, secret) {
				t.Errorf("transcript of %q: %q", messages, l.Text)
			}
		}
		if r.Messages.Steps() < 1 || strings.Contains(Conversation("Tea", "tea", []*Run{r}, hide), secret) {
			t.Errorf("conversation of %q", messages)
		}
	})
}

func FuzzFoundation(f *testing.F) {
	f.Add("app.py", "import foundation\n", `{"runtime":"python","port":8000}`)
	f.Add("kaisen.json", "{", `{"runtime":["python"],"database":null}`)
	f.Add("x.py", "\"\"\"\nimport json\n\"\"\"; from . import (a,\n b) # c", "[]")
	f.Fuzz(func(t *testing.T, path, text, manifest string) {
		files := map[string]string{"requirements.txt": text, "kaisen.json": manifest}
		if p, err := CleanPath(path); err == nil {
			files[p] = text
			if q, err := CleanPath(p); err != nil || q != p {
				t.Errorf("%q became %q and then %q, %v", path, p, q, err)
			}
		}
		for p := range Admit(files) {
			if OfFoundation(p) {
				t.Errorf("a stranger's %q was let in", p)
			}
		}
		l := Lay(files, 0)
		if again := Lay(apply(files, l.Changes), 0); again.Changes != nil && !l.Keep {
			t.Errorf("%q isn't settled: %+v", files, again.Changes)
		}
	})
}

func FuzzArchive(f *testing.F) {
	f.Add("a.py", "x", []byte{0})
	f.Add("../a", "x", []byte("y"))
	f.Add("caf\u00e9/"+strings.Repeat("n", 120), "", []byte{})
	at := time.Unix(1_800_000_000, 0)
	f.Fuzz(func(t *testing.T, path, text string, picture []byte) {
		b, err := Archive("tea", []File{{path, []byte(text)}}, []File{{"uploads/a.png", picture}}, at)
		if _, wrong := CleanPath(path); wrong != nil {
			if err == nil {
				t.Errorf("%q was packed", path)
			}
			return
		}
		if err != nil {
			return // a name that tar can't hold
		}
		z, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for r := tar.NewReader(z); ; n++ {
			h, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil || !strings.HasPrefix(h.Name, "tea/") || strings.Contains("/"+h.Name+"/", "/../") || h.Typeflag != tar.TypeReg {
				t.Fatalf("%q gave %+v, %v", path, h, err)
			}
		}
		if n != 3 {
			t.Errorf("%d files", n)
		}
	})
}
