package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type reply struct {
	Status            int
	Reason, Body, How string // Body holds bytes as U+0000 to U+00FF
	Headers           map[string]string
}

type request struct {
	Method, Path, Body string
	Headers            map[string]string
}

type transcript struct {
	Name   string
	Argv   []string
	Env    map[string]*string // null: not set
	Stdin  string
	Files  map[string]string
	Routes map[string][]reply
	Want   struct {
		Code     int
		Out, Err string
		Files    map[string]string
		Requests []request
	}
}

func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, x := range b {
		r[i] = rune(x)
	}
	return string(r)
}

func fromLatin1(s string) []byte {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		b = append(b, byte(r))
	}
	return b
}

var agoMark = regexp.MustCompile(`@(-?\d+)s(\w*)@`)

// scripted is a server that answers from routes and remembers the requests, like the one in parity.py.
type scripted struct {
	*httptest.Server
	mu       sync.Mutex
	routes   map[string][]reply
	requests []request
	blobs    []string // headers of the requests to storage links, as text
}

func serve(t *testing.T, routes map[string][]reply) *scripted {
	s := &scripted{routes: routes}
	s.Server = httptest.NewServer(http.HandlerFunc(s.answer))
	t.Cleanup(s.Close)
	return s
}

func (s *scripted) answer(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	seen := request{r.Method, r.RequestURI, latin1(body), map[string]string{"host": "127.0.0.1:PORT"}}
	for k, v := range r.Header {
		if k != "User-Agent" && k != "Accept-Encoding" {
			seen.Headers[strings.ToLower(k)] = v[0]
		}
	}
	if len(body) > 0 {
		seen.Headers["content-length"] = strconv.Itoa(len(body))
	}
	s.requests = append(s.requests, seen)
	if strings.Contains(r.URL.Path, "/blob") {
		s.blobs = append(s.blobs, fmt.Sprint(r.Header))
	}
	key := r.Method + " " + r.RequestURI
	if s.routes[key] == nil {
		key, _, _ = strings.Cut(key, "?")
	}
	left := s.routes[key]
	if left == nil {
		left = []reply{{Status: 404, Body: `{"detail": "nope"}`}}
	} else if len(left) > 1 {
		s.routes[key] = left[1:]
	}
	a := left[0]
	conn, _, _ := w.(http.Hijacker).Hijack()
	defer conn.Close()
	text := agoMark.ReplaceAllStringFunc(strings.ReplaceAll(a.Body, "{blob}", s.URL+"/blob"), func(m string) string {
		p := agoMark.FindStringSubmatch(m)
		secs, _ := strconv.Atoi(p[1])
		layout := map[string]string{"": "2006-01-02T15:04:05.000000+00:00", "Z": "2006-01-02T15:04:05.000000Z", "naive": "2006-01-02T15:04:05"}[p[2]]
		return time.Now().UTC().Add(-time.Duration(secs) * time.Second).Format(layout)
	})
	data := fromLatin1(text)
	switch a.How {
	case "close":
		return
	case "hang":
		time.Sleep(400 * time.Millisecond)
		return
	case "reset", "cut by reset":
		defer conn.(*net.TCPConn).SetLinger(0)
	}
	if a.How == "reset" {
		return
	}
	if a.How == "garbage" {
		io.WriteString(conn, "this is not HTTP\r\n\r\n")
		return
	}
	if a.Reason == "" {
		a.Reason = http.StatusText(a.Status)
	}
	fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\n", a.Status, a.Reason)
	for k, v := range a.Headers {
		fmt.Fprintf(conn, "%s: %s\r\n", k, v)
	}
	switch {
	case a.How == "chunks cut":
		io.WriteString(conn, "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")
		return
	case strings.HasPrefix(a.How, "cut"):
		fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n", len(data)+100)
	case a.Status == 204:
		io.WriteString(conn, "Connection: close\r\n\r\n")
	default:
		fmt.Fprintf(conn, "Connection: close\r\nContent-Length: %d\r\n\r\n", len(data))
	}
	conn.Write(data)
	if a.How == "cut by reset" {
		time.Sleep(50 * time.Millisecond)
	}
}

// result is what one run of the command line did.
type result struct {
	code     int
	out, err string
}

// start runs a command line in its own directory with stdin as a file. change adjusts the timing, for example.
func start(t *testing.T, s *scripted, stdin string, change func(*cli), argv ...string) result {
	t.Helper()
	in := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(in, []byte(stdin), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(in)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out, errs bytes.Buffer
	c := newCLI("test", f, &out, &errs)
	c.poll, c.kaisenPoll = time.Millisecond, time.Millisecond
	if change != nil {
		change(c)
	}
	code := c.main(argv)
	port := "no server"
	if s != nil {
		port = s.URL[strings.LastIndex(s.URL, ":")+1:]
	}
	return result{code, strings.ReplaceAll(out.String(), port, "PORT"), strings.ReplaceAll(errs.String(), port, "PORT")}
}

const testToken = "not-the-token"

func setEnv(t *testing.T, s *scripted) {
	for _, k := range []string{"PICOPAAS_PROJECT", "SSL_CERT_FILE", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("COLUMNS", "80")
	t.Setenv("PICOPAAS_TOKEN", testToken)
	t.Setenv("PICOPAAS_URL", s.URL)
}

// TestTranscripts replays what the Python command line did, as recorded by parity/run.sh --write.
func TestTranscripts(t *testing.T) {
	f, err := os.Open("../../testdata/transcripts.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines, n := bufio.NewScanner(f), 0
	lines.Buffer(nil, 1<<20)
	for ; lines.Scan(); n++ {
		var c transcript
		if err := json.Unmarshal(lines.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		t.Run(c.Name, func(t *testing.T) { replay(t, c) })
	}
	if n < 230 || lines.Err() != nil {
		t.Errorf("only %d cases: %v", n, lines.Err())
	}
}

func replay(t *testing.T, c transcript) {
	s := serve(t, maps.Clone(c.Routes))
	setEnv(t, s)
	for k, v := range c.Env {
		if t.Setenv(k, ""); v == nil {
			os.Unsetenv(k)
		} else {
			port := s.URL[strings.LastIndex(s.URL, ":")+1:]
			t.Setenv(k, strings.NewReplacer("{url}", s.URL, "{port}", port).Replace(*v))
		}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	for name, content := range c.Files {
		os.MkdirAll(filepath.Dir(name), 0o700)
		if err := os.WriteFile(name, fromLatin1(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := start(t, s, string(fromLatin1(c.Stdin)), nil, c.Argv...)
	if want := (result{c.Want.Code, c.Want.Out, c.Want.Err}); got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if strings.Contains(got.out+got.err, testToken) {
		t.Error("the output has the API key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.EqualFunc(s.requests, c.Want.Requests, func(a, b request) bool { return reflect.DeepEqual(a, b) }) {
		t.Errorf("requests %+v\nwant     %+v", s.requests, c.Want.Requests)
	}
	for _, b := range s.blobs {
		if strings.Contains(b, testToken) {
			t.Error("the API key went to the storage service")
		}
	}
	files := map[string]string{}
	filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(path)
			files[path] = latin1(b)
		}
		return nil
	})
	if !maps.Equal(files, c.Want.Files) {
		t.Errorf("files %q\nwant  %q", files, c.Want.Files)
	}
}
