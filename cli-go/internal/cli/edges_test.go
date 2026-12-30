package cli

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/seaburr/picopaas/cli/internal/py"
)

func ok(v any) reply {
	b, _ := json.Marshal(v)
	return reply{Status: 200, Body: latin1(b)}
}

type m = map[string]any

var demo = ok([]m{{"id": 5, "name": "demo", "hostname": "h", "status": "running"}})

// one runs a command line against routes, and returns the result and the number of requests.
func one(t *testing.T, routes map[string][]reply, stdin string, change func(*cli), argv ...string) (result, int) {
	t.Helper()
	if routes["GET /apps"] == nil {
		routes["GET /apps"] = []reply{demo}
	}
	s := serve(t, routes)
	setEnv(t, s)
	r := start(t, s, stdin, change, argv...)
	s.mu.Lock()
	defer s.mu.Unlock()
	return r, len(s.requests)
}

func expect(t *testing.T, got result, code int, parts ...string) {
	t.Helper()
	if got.code != code {
		t.Errorf("exit code %d, want %d: %+v", got.code, code, got)
	}
	for _, p := range parts {
		if !strings.Contains(got.out+got.err, p) {
			t.Errorf("no %q in %+v", p, got)
		}
	}
}

func TestRunPollsAndGivesUp(t *testing.T) {
	status := func(s string) reply { return ok(m{"id": 3, "status": s, "timeout_seconds": 1, "exit_code": 4}) }
	routes := func() map[string][]reply {
		return map[string][]reply{"POST /apps/5/runs": {status("pending")}, "GET /apps/5/runs/3": {status("running"), status("failed")},
			"GET /apps/5/runs/3/logs": {ok(m{"lines": []string{"x"}})}}
	}
	got, n := one(t, routes(), "", nil, "run", "demo", "--", "ls")
	if expect(t, got, 4, "x\n", "The run failed."); n != 5 {
		t.Errorf("%d requests", n)
	}
	got, _ = one(t, routes(), "", func(c *cli) { c.runGrace = -time.Hour }, "run", "demo", "--", "ls")
	expect(t, got, 1, "The run is taking too long to report back. Check it with: picopaas logs demo or GET /apps/5/runs/3.")
}

func TestExportPollsAndGivesUp(t *testing.T) {
	t.Chdir(t.TempDir())
	routes := func(states ...reply) map[string][]reply {
		return map[string][]reply{
			"GET /apps/5/backups": {ok(m{"feature_enabled": true, "backups": []m{{"id": 12, "status": "succeeded"}}})}, "GET /blob/x": {ok("data")},
			"POST /apps/5/backups/sets/12/download": {ok(m{"export_id": 9})}, "GET /apps/5/backups/exports/9": states}
	}
	wait, ready := ok(m{"status": "pending"}), ok(m{"status": "ready", "url": "{blob}/x"})
	got, n := one(t, routes(wait, wait, ready), "", nil, "backup", "download", "demo")
	if expect(t, got, 0, "to backup-12.tar.gz."); n != 7 || strings.Count(got.err, "Preparing the download (pending)...") != 1 {
		t.Errorf("%d requests, %q", n, got.err)
	}
	got, _ = one(t, routes(wait), "", func(c *cli) { c.exportWait = -1 }, "backup", "download", "demo")
	expect(t, got, 1, "error: The download is taking too long to prepare.")
}

func TestWatch(t *testing.T) {
	b := func(status string, more m) reply {
		v := m{"id": 11, "name": "n", "status": status, "runs": []m{{"id": 2, "status": "running", "step": 4, "last_tool": "write_file"}}}
		for k, x := range more {
			v[k] = x
		}
		return ok(v)
	}
	run, idle := b("running", nil), b("queued", m{"runs": []m{}})
	ask := b("running", m{"inbox": []m{{"id": 1, "kind": "question", "status": "open", "text": "Why?"}}})
	got, n := one(t, map[string][]reply{"GET /kaisen/builds/11": {idle, run, run, ask}}, "", nil, "kaisen", "status", "11", "--watch")
	if expect(t, got, 2, "status: running (step 4, write_file)", "[1] Why?"); n != 4 {
		t.Errorf("%d requests", n)
	}

	interrupt := func(delay time.Duration) {
		time.Sleep(delay)
		syscall.Kill(os.Getpid(), syscall.SIGINT)
	}
	stopped := "Stopped watching. The build keeps going"
	got, _ = one(t, map[string][]reply{"GET /kaisen/builds/11": {run}}, "", func(c *cli) {
		c.kaisenPoll = time.Minute
		go interrupt(300 * time.Millisecond)
	}, "kaisen", "status", "11", "--watch")
	expect(t, got, 130, stopped)
	got, _ = one(t, map[string][]reply{"GET /kaisen/builds/11": {run, {How: "hang"}}}, "", func(c *cli) { go interrupt(200 * time.Millisecond) },
		"kaisen", "status", "11", "--watch")
	expect(t, got, 130, stopped)
}

func TestRestoreQuestion(t *testing.T) {
	terminal := func(c *cli) { c.isTerminal = func(*os.File) bool { return true } }
	for typed, want := range map[string]string{" demo \n": "Restore queued as run 40", "demo": "Restore queued", "no\n": "The name doesn't match", "": "No name was typed"} {
		routes := map[string][]reply{"POST /apps/5/backups/31/restore": {ok(m{"id": 40})}}
		got, n := one(t, routes, typed, terminal, "backup", "restore", "demo", "31")
		code := 1
		if strings.HasPrefix(want, "Restore") {
			code = 0
		}
		if expect(t, got, code, want, "Type the app's name (demo) to confirm: "); n != 2-code {
			t.Errorf("%q: %d requests", typed, n)
		}
	}
	got, _ := one(t, map[string][]reply{}, "demo\n", nil, "backup", "restore", "demo", "31")
	expect(t, got, 1, "Not a terminal: pass --confirm demo")
	c := newCLI("test", os.Stdin, os.Stdout, io.Discard)
	if terminal(c); c.prompts() != io.Discard {
		t.Error("on a terminal the question belongs on the error stream")
	}
}

func TestTimeouts(t *testing.T) {
	short := func(c *cli) { c.timeout = 100 * time.Millisecond }
	got, _ := one(t, map[string][]reply{"GET /apps": {{How: "hang"}}}, "", short, "apps")
	expect(t, got, 1, "error: Timed out after 0s waiting for http://127.0.0.1:PORT. Try again, and check PICOPAAS_URL.")

	// An answer that keeps coming isn't cut off, however long it takes; neither is a second request after a pause.
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for _, piece := range []string{"[", " ", " ", "]"} {
			time.Sleep(60 * time.Millisecond)
			io.WriteString(w, piece)
			w.(http.Flusher).Flush()
		}
	}))
	defer s.Close()
	c := newCLI("test", nil, io.Discard, io.Discard)
	t.Setenv("PICOPAAS_URL", s.URL)
	t.Setenv("PICOPAAS_TOKEN", testToken)
	short(c)
	c.connect()
	for range 2 {
		if list := c.list("GET", "/x"); len(list) != 0 {
			t.Error(list)
		}
		time.Sleep(70 * time.Millisecond)
	}
}

func TestProxyAndCertificates(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.Proto) }))
	s.Config.ErrorLog = nil
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()
	get := func(change func(*http.Transport)) (string, error) {
		c := newCLI("test", nil, nil, nil)
		h := c.newHTTP(time.Second)
		if change != nil {
			change(h.Transport.(*http.Transport))
		}
		resp, err := h.Get(s.URL)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return string(b), err
	}
	t.Setenv("SSL_CERT_FILE", "")
	if _, err := get(nil); err == nil {
		t.Error("an unknown certificate was accepted")
	} else if class, _ := explain(err); class != "ConnectError" {
		t.Error(class, err)
	}
	roots := filepath.Join(t.TempDir(), "roots.pem")
	os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0o600)
	t.Setenv("SSL_CERT_FILE", roots)
	if proto, err := get(nil); err != nil || proto != "HTTP/1.1" {
		t.Error(proto, err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer proxy.Close()
	at, _ := url.Parse(proxy.URL)
	_, err := get(func(tr *http.Transport) { tr.Proxy = http.ProxyURL(at) })
	if class, why := explain(err); class != "ProxyError" || why != "403 Forbidden" {
		t.Error(class, why)
	}
	for _, path := range []string{"/nope", os.DevNull} {
		t.Setenv("SSL_CERT_FILE", path)
		got, _ := failed(func() { get(nil) })
		if !strings.HasPrefix(got, "Can't use SSL_CERT_FILE "+path+": ") {
			t.Error(got)
		}
	}

	t.Setenv("SSL_CERT_FILE", "")
	t.Setenv("PICOPAAS_TOKEN", testToken)
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTP_PROXY", "http://a")
	t.Setenv("ALL_PROXY", "http://b")
	newCLI("test", nil, nil, nil).connect()
	if a, b := os.Getenv("HTTP_PROXY"), os.Getenv("HTTPS_PROXY"); a != "http://a" || b != "http://b" {
		t.Error(a, b)
	}
}

// failed runs f and returns the message it fails with.
func failed(f func()) (msg string, bad bool) {
	defer func() {
		if r := recover(); r != nil {
			msg, bad = string(r.(failure)), true
		}
	}()
	f()
	return "", false
}

func TestExplain(t *testing.T) {
	op := func(op string, err error) error { return &url.Error{Op: "Get", Err: &net.OpError{Op: op, Err: err}} }
	reset := syscall.ECONNRESET
	for _, c := range []struct {
		err        error
		class, why string
	}{
		{op("dial", syscall.ECONNREFUSED), "ConnectError", "Connection refused"},
		{op("dial", syscall.ETIMEDOUT), "ConnectTimeout", ""},
		{op("read", os.ErrDeadlineExceeded), "ReadTimeout", ""},
		{op("read", reset), "ReadError", "Connection reset by peer"},
		{op("write", reset), "WriteError", ""},
		{&net.DNSError{Err: "no such host", Name: "x"}, "ConnectError", "no such host"},
		{io.EOF, "RemoteProtocolError", "Server disconnected without sending a response."},
		{cutOff{3, 9}, "RemoteProtocolError", "(received 3 bytes, expected 9)"},
		{cutOff{3, -1}, "RemoteProtocolError", "(incomplete chunked read)"},
		{errors.New("http: ContentLength=5 with Body length 3"), "LocalProtocolError", ""},
		{errors.New("other"), "RemoteProtocolError", "other"},
		{wrapDecoding(cutOff{3, 9}), "RemoteProtocolError", ""},
		{wrapDecoding(errors.New("gzip: invalid checksum")), "DecodingError", "invalid checksum"},
	} {
		if class, why := explain(c.err); class != c.class || !strings.Contains(why, c.why) {
			t.Errorf("%v: %s, %s", c.err, class, why)
		}
	}
}

func TestStorageErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	os.WriteFile("secret", []byte("x"), 0)
	link := func(at string) map[string][]reply {
		return map[string][]reply{"POST /apps/5/storage/presign": {ok(m{"url": at, "headers": m{"host": "bucket.example.com"}})}}
	}
	if os.Getuid() != 0 {
		got, _ := one(t, link("{blob}/x"), "", nil, "storage", "upload", "demo", "secret")
		expect(t, got, 1, "error: Can't read secret: Permission denied")
	}
	os.WriteFile("f", []byte("abc"), 0o600)
	got, _ := one(t, link("http://a:b"), "", nil, "storage", "upload", "demo", "f")
	expect(t, got, 1, "Upload failed (InvalidURL).")
	routes := link("{blob}/x")
	routes["PUT /blob/x"] = []reply{{Status: 200}}
	s := serve(t, routes)
	routes["GET /apps"] = []reply{demo}
	setEnv(t, s)
	expect(t, start(t, s, "", nil, "storage", "upload", "demo", "f"), 0, "Uploaded f (0.0 MB) to demo's bucket as f.")
	if len(s.blobs) != 1 || strings.Contains(s.blobs[0], testToken) || strings.Contains(s.blobs[0], "Authorization") {
		t.Error(s.blobs)
	}
	if runtime.GOOS == "linux" { // a disk that is always full
		routes = link("{blob}/x")
		routes["GET /blob/x"] = []reply{ok("data")}
		got, _ = one(t, routes, "", nil, "storage", "download", "demo", "x", "-o", "/dev/full")
		expect(t, got, 1, "Can't write /dev/full: no space left on device")
	}
}

func TestUnreadableAnswers(t *testing.T) {
	for _, c := range []struct {
		body string
		argv string
	}{
		{`5`, "apps"}, {`[5]`, "apps"}, {`["x"]`, "status demo"}, {`[{"id": 5, "name": "demo", "image": 5}]`, "export demo"},
		{`[{"id": 5, "name": "demo", "hostname": "h", "status": "s", "image": "i", "volume": 5}]`, "status demo"},
		{`[{"id": 5, "name": "demo", "hostname": "h", "status": "s", "image": "i", "replicas": "many"}]`, "status demo"},
		{"\xff", "apps"}, {strings.Repeat("[", 100000), "apps"}, {``, "apps"},
	} {
		got, _ := one(t, map[string][]reply{"GET /apps": {{Status: 200, Body: latin1([]byte(c.body))}}}, "", nil, strings.Fields(c.argv)...)
		expect(t, got, 1, "error: PicoPaaS sent an answer that this command can't read")
	}
	truths := map[string]bool{`null`: false, `0`: false, `0.0`: false, `""`: false, `[]`: false, `{}`: false, `false`: false, `1`: true, `0.5`: true, `"0"`: true, `[0]`: true, `{"a":0}`: true, `true`: true}
	for text, want := range truths {
		if v, err := py.Decode([]byte(text)); err != nil || truthy(v) != want {
			t.Errorf("%s: %v %v", text, v, err)
		}
	}
}

func TestVersion(t *testing.T) {
	t.Setenv("PICOPAAS_TOKEN", "")
	if got := start(t, nil, "", nil, "--version"); got != (result{0, "picopaas test\n", ""}) {
		t.Error(got)
	}
}

func TestEntryPoint(t *testing.T) {
	t.Setenv("PICOPAAS_TOKEN", "")
	if code := Main("test", []string{"apps"}, os.Stdin, io.Discard, io.Discard); code != 1 {
		t.Error(code)
	}
	t.Setenv("COLUMNS", "")
	if n := newCLI("test", nil, nil, nil).columns(); n <= 0 {
		t.Error(n)
	}
	defer func() {
		if recover() == nil {
			t.Error("a mistake in the program must not look like an ordinary error")
		}
	}()
	c := newCLI("test", nil, io.Discard, io.Discard)
	c.ctx = context.TODO()
	c.err = nil // the missing token can't be reported
	c.main([]string{"apps"})
}

func FuzzArguments(f *testing.F) {
	for _, s := range []string{"status\x00demo", "run\x00a\x00--\x00ls", "-vh", "logs\x00a\x00--tail=\u0665", "kaisen\x00new\x00--no", "backup\x00download\x00a\x00-o\x00x\x001", "-\xff"} {
		f.Add(s, 80)
	}
	f.Fuzz(func(t *testing.T, s string, width int) {
		v, exit := newParser().Parse(strings.Split(s, "\x00"), width%300)
		if (v["run"] != nil) == (exit != nil) {
			t.Errorf("%q: %v %v", s, v, exit)
		}
		if exit != nil && exit.Code != 0 && exit.Code != 2 {
			t.Error(exit.Code)
		}
	})
}

func FuzzErrorAnswer(f *testing.F) {
	f.Add([]byte(`{"detail": [{"loc": ["body", 1], "msg": "Value error, x"}, 5]}`))
	f.Add([]byte("<html>\xff"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if text := detail(&http.Response{Status: "502 Bad Gateway"}, data); text == "" || strings.ToValidUTF8(text, "") != text {
			t.Errorf("%q: %q", data, text)
		}
	})
}
