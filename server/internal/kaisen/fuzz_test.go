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

	"github.com/seaburr/picopaas/server/internal/pyjson"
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

// FuzzPreview feeds the worker what an app that somebody else wrote may answer or log.
func FuzzPreview(f *testing.F) {
	f.Add("a=1; Path=/x; Max-Age=5", "/x/y?z", "KAISEN_TESTS_BEGIN\nok\nKAISEN_TESTS_RESULT fail exit=1 sha=0123456789ab", `[{"type":"error","message":"not-the-password","count":3}]`)
	f.Add("b=\"2\"; Domain=.x.example.com; Expires=Thu, 01 Jan 1970 00:00:00 GMT", "/", "x\x1b[31mnot-the-password", `[5,{"message":[1]},{}]`)
	f.Add("=;;=", "//", "KAISEN_TESTS_BEGIN", "[")
	f.Fuzz(func(t *testing.T, cookie, path, log, events string) {
		const secret, host = "not-the-password", "x.example.com"
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		hide, j := NewMask(secret), &jar{}
		j.hide([]string{cookie})
		j.keep(host, path, []string{cookie, cookie}, time.Unix(1_800_000_000, 0), false)
		if line := j.line(host, path, false); strings.ContainsAny(line, "\r\n\x00") || len(line) > 8*maxHeader || len(j.all) > 1 {
			t.Errorf("%q is sent back as %q", cookie, line)
		}
		if j.line("y.example.com", path, false) != "" {
			t.Errorf("%q went to another address", cookie)
		}
		if r := readTests(log); r != nil && (len(r.tail) > testTail || len(r.sha) > 12) {
			t.Errorf("%q: %+v", log, r)
		}
		if s := leadsTo(log); strings.ContainsAny(s, "\r\n\x00\x1b") {
			t.Errorf("%q leads to %q", log, s)
		}
		if s := clipLog([]string{hide.tidy(log)}); strings.Contains(s, secret) || len(s) > logBytes {
			t.Errorf("%q is kept as %q", log, s)
		}
		v, _ := pyjson.Unmarshal([]byte(events))
		if s := browserSection(v, hide); strings.Contains(s, secret) || len(s) > maxBrowserPart+20 {
			t.Errorf("%q is shown as %q", events, s)
		}
		if r, err := checkRequest(pyjson.Obj{{K: "method", V: "GET"}, {K: "path", V: path}, {K: "headers", V: pyjson.Obj{{K: log, V: cookie}}}}); err == nil &&
			(strings.ContainsAny(r.path, " \r\n@\\") || strings.ContainsAny(cookie, "\r\n") || r.header.Get("Host") != "") {
			t.Errorf("%q with %q: %q was let through", path, log, cookie)
		}
	})
}

// FuzzVerdicts feeds it what a registry or another model may answer.
func FuzzVerdicts(f *testing.F) {
	f.Add(`{"versions":{"1.0.0":{"engines":{"node":">=18 <23 || ^24"}}}}`, `{"verdict":"changes","findings":["a","b"]}`, "~=3.8, !=3.9.*", "- [ ] a")
	f.Add(`{"releases":{"1.0":[{"requires_python":">=3.8","upload_time_iso_8601":5},{"yanked":true}]}}`, `{"findings":[{"kind":"outdated","ecosystem":"npm","name":"vue","current":"^2"}]}`, "18 - 22", "vue ^2")
	f.Fuzz(func(t *testing.T, registry, verdict, rule, text string) {
		doc, _ := pyjson.Unmarshal([]byte(registry))
		for _, p := range []Package{readNpm(doc), readPyPI(doc)} {
			if p.Status == "ok" && !pypiVersion.MatchString(p.Latest) && !npmVersion.MatchString(p.Latest) {
				t.Errorf("%q has the version %q", registry, p.Latest)
			}
			p.Ecosystem, p.Name = "npm", "vue"
			if v, err := pyjson.Unmarshal([]byte(showPackages([]Package{p}))); err != nil || v == nil {
				t.Errorf("%q: %v", registry, err)
			}
			v, _ := pyjson.Unmarshal([]byte(verdict))
			in, _ := v.(pyjson.Obj)
			checked{{"npm", "vue"}: p}.verdict(in, "m", text, false)
			if got := texts(get(verdictOf(in, "m"), "findings")); len(got) > maxFindings {
				t.Errorf("%q: %d findings", verdict, len(got))
			}
		}
		nodeFits(rule, runtimeNode)
		pythonFits(rule, runtimePy)
		if v := cleanRange(rule); v != "" {
			asksFor(text, "vue", v)
		}
		planGate(text, nil)
		fromCDN(text)
	})
}
