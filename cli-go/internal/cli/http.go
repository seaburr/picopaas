package cli

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/seaburr/picopaas/cli/internal/py"
)

// headerValue is what an HTTP header can hold.
var headerValue = regexp.MustCompile(`^[!-~]+([ \t]+[!-~]+)*$`)

func (c *cli) connect() {
	base, ok := os.LookupEnv("PICOPAAS_URL")
	if !ok {
		base = defaultURL
	}
	c.base = strings.TrimRight(base, "/")
	c.token = os.Getenv("PICOPAAS_TOKEN")
	if c.token == "" {
		fail("PICOPAAS_TOKEN is not set. Create an API key at %s/keys and run: export PICOPAAS_TOKEN=pp_sk_...", c.base)
	}
	if !headerValue.MatchString(c.token) {
		fail("PICOPAAS_TOKEN has a space, a line break or another character that an API key can't have. Set it again.")
	}
	if all := firstEnv("ALL_PROXY", "all_proxy"); all != "" { // Go reads only the other two
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
			if firstEnv(k, strings.ToLower(k)) == "" {
				os.Setenv(k, all)
			}
		}
	}
	c.http = c.newHTTP(c.timeout)
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// newHTTP makes a client that, like httpx, speaks HTTP/1.1, doesn't follow redirects and limits each read and write
// rather than the whole request. No limit if timeout is 0.
func (c *cli) newHTTP(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout}
	t := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSHandshakeTimeout: timeout,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: extraRoots()},
		ProxyConnectHeader:  http.Header{"Accept": {"*/*"}, "User-Agent": {""}},
		OnProxyConnectResponse: func(_ context.Context, _ *url.URL, _ *http.Request, r *http.Response) error {
			if r.StatusCode >= 300 {
				return proxyError(r.Status)
			}
			return nil
		},
		DisableCompression: true, // decoded below, so that stored .gz files are treated as httpx does
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil || timeout == 0 {
				return conn, err
			}
			return &limitedConn{conn, timeout}, nil
		},
	}
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// extraRoots honors SSL_CERT_FILE on macOS and Windows too, where Go would ignore it.
func extraRoots() *x509.CertPool {
	path := os.Getenv("SSL_CERT_FILE")
	if path == "" {
		return nil
	}
	pem, err := os.ReadFile(path)
	pool := x509.NewCertPool()
	if err == nil && !pool.AppendCertsFromPEM(pem) {
		err = errors.New("it has no certificates")
	}
	if err != nil {
		fail("Can't use SSL_CERT_FILE %s: %s.", path, reason(err))
	}
	return pool
}

// limitedConn gives up when nothing was read or written for a while.
type limitedConn struct {
	net.Conn
	limit time.Duration
}

func (l *limitedConn) Read(b []byte) (int, error) {
	l.SetReadDeadline(time.Now().Add(l.limit))
	return l.Conn.Read(b)
}

func (l *limitedConn) Write(b []byte) (int, error) {
	l.SetDeadline(time.Now().Add(l.limit)) // restarts a read that has been waiting since the previous answer, too
	return l.Conn.Write(b)
}

// send makes one API request and returns the body of a successful answer.
func (c *cli) send(method, path string, body any) []byte {
	var payload io.Reader
	if body != nil {
		text := py.JSON(body)
		if !utf8.ValidString(text) {
			fail("One of the arguments isn't valid UTF-8 text.")
		}
		payload = strings.NewReader(text)
	}
	resp, data, err := c.exchange(method, path, payload)
	if err != nil {
		if c.ctx.Err() != nil {
			return nil // Ctrl-C; the caller checks
		}
		fail("%s", c.networkError(err))
	}
	if resp.StatusCode >= 400 {
		fail("%s", c.httpError(resp, data))
	}
	return data
}

func (c *cli) exchange(method, path string, body io.Reader) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(c.ctx, method, c.base+path, body)
	if err != nil {
		return nil, nil, err
	}
	c.addHeaders(req)
	req.Header.Set("Authorization", "Bearer "+c.token)
	if user := req.URL.User; user != nil { // httpx lets these win over the key
		pass, _ := user.Password()
		req.SetBasicAuth(user.Username(), pass)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.GetBody = nil // a write is never sent twice
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	r := decoded(resp)
	data, err := io.ReadAll(r)
	return resp, data, err
}

func (c *cli) addHeaders(req *http.Request) {
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("User-Agent", "picopaas-cli/"+c.version)
}

func (c *cli) obj(method, path string, body any) obj { return asObj(c.json(method, path, body)) }
func (c *cli) list(method, path string) []obj        { return asList(c.json(method, path, nil)) }

func (c *cli) json(method, path string, body any) any {
	data := c.send(method, path, body)
	if c.ctx.Err() != nil {
		return nil
	}
	v, err := py.Decode(data)
	if err != nil {
		badAnswer()
	}
	return v
}

// body builds a JSON object from keys and values.
func body(pairs ...any) py.Obj {
	o := py.Obj{}
	for i := 0; i < len(pairs); i += 2 {
		o = append(o, py.Field{K: pairs[i].(string), V: pairs[i+1]})
	}
	return o
}

func (c *cli) httpError(resp *http.Response, data []byte) string {
	code, text := resp.StatusCode, detail(resp, data)
	switch {
	case code == 401:
		return fmt.Sprintf("Not logged in. Your PICOPAAS_TOKEN is missing, wrong or revoked. Create a new key at %s/keys.", c.base)
	case code >= 500:
		text = fmt.Sprintf("PicoPaaS had a problem (%d): %s Try again; if it keeps happening, tell an administrator.", code, text)
	}
	if c.verbose {
		return fmt.Sprintf("%d: %s", code, text)
	}
	return text // a 4xx detail is written to be read as it is
}

// detail is the server's own explanation, else the body, else the status text.
func detail(resp *http.Response, data []byte) string {
	v, _ := py.Decode(data)
	if o, ok := v.(py.Obj); ok {
		d := obj(o).opt("detail")
		if list, ok := d.([]any); ok { // validation errors
			lines := make([]string, len(list))
			for i, x := range list {
				lines[i] = validationLine(x)
			}
			d = strings.Join(lines, "; ")
		}
		if truthy(d) {
			return py.Str(d)
		}
	}
	if len(data) > 0 {
		return strings.ToValidUTF8(string(data), "\ufffd")
	}
	_, text, _ := strings.Cut(resp.Status, " ")
	return text
}

func validationLine(v any) string {
	d, ok := v.(py.Obj)
	if !ok {
		return py.Str(v)
	}
	msg, ok := d.Get("msg")
	if !ok {
		msg = v
	}
	text := strings.TrimPrefix(py.Str(msg), "Value error, ")
	var loc []string
	for _, p := range obj(d).strs("loc") {
		if p != "body" {
			loc = append(loc, p)
		}
	}
	if loc == nil {
		return text
	}
	return strings.Join(loc, ".") + ": " + text
}

func (c *cli) networkError(err error) string {
	class, why := explain(err)
	if strings.HasSuffix(class, "Timeout") {
		return fmt.Sprintf("Timed out after %ds waiting for %s. Try again, and check PICOPAAS_URL.", int(c.timeout.Seconds()), c.base)
	}
	return fmt.Sprintf("Can't reach %s (%s: %s). Check your network and PICOPAAS_URL.", c.base, class, why)
}

type decodingError struct{ error }

// proxyError is the status of a proxy that refused.
type proxyError string

func (e proxyError) Error() string { return string(e) }

// cutOff is an answer that ended too early.
type cutOff struct{ got, want int64 }

func (e cutOff) Error() string {
	if e.want < 0 {
		return "peer closed connection without sending complete message body (incomplete chunked read)"
	}
	return fmt.Sprintf("peer closed connection without sending complete message body (received %d bytes, expected %d)", e.got, e.want)
}

// explain names an error as httpx does, because the messages show that name.
func explain(err error) (class, why string) {
	var op *net.OpError
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	var decoding decodingError
	var proxy proxyError
	var cut cutOff
	var timeout interface{ Timeout() bool }
	var ue *url.Error
	why = err.Error()
	if errors.As(err, &ue) {
		why = ue.Err.Error() // without the URL, which may be a signed one
	}
	var no syscall.Errno
	if errors.As(err, &no) {
		why = fmt.Sprintf("[Errno %d] %s", int(no), capital(no.Error()))
	}
	switch {
	case errors.As(err, &decoding):
		return "DecodingError", why
	case errors.As(err, &cut):
		return "RemoteProtocolError", why
	case errors.As(err, &timeout) && timeout.Timeout() && errors.As(err, &op) && op.Op == "dial":
		return "ConnectTimeout", why
	case errors.As(err, &timeout) && timeout.Timeout():
		return "ReadTimeout", why
	case strings.Contains(why, "unsupported protocol scheme"), strings.Contains(why, "no Host in request URL"):
		return "UnsupportedProtocol", "Request URL is missing an 'http://' or 'https://' protocol."
	case errors.As(err, &proxy):
		return "ProxyError", why
	case ue != nil && ue.Op == "parse":
		return "InvalidURL", why
	case errors.As(err, &dns), errors.As(err, &op) && op.Op == "dial", errors.As(err, &cert), errors.As(err, &record), errors.As(err, &alert):
		return "ConnectError", why
	case errors.As(err, &op) && op.Op == "write":
		return "WriteError", why
	case errors.As(err, &op):
		return "ReadError", why
	case strings.Contains(why, "with Body length"):
		return "LocalProtocolError", why
	case errors.Is(err, io.EOF), strings.Contains(why, "server closed idle connection"):
		return "RemoteProtocolError", "Server disconnected without sending a response."
	}
	return "RemoteProtocolError", why
}

// decoded is the body without its Content-Encoding, which httpx removes even from a stored file. An encoding that wasn't
// asked for stays as it is.
func decoded(resp *http.Response) io.Reader {
	var r io.Reader = &countedBody{r: resp.Body, want: resp.ContentLength}
	names := strings.Split(strings.ToLower(resp.Header.Get("Content-Encoding")), ",")
	for i := len(names) - 1; i >= 0; i-- {
		switch strings.TrimSpace(names[i]) {
		case "gzip":
			r = &unpacker{src: bufio.NewReader(r), open: func(src *bufio.Reader) (io.Reader, error) {
				z, err := gzip.NewReader(src)
				if err == nil {
					z.Multistream(false)
				}
				return z, err
			}}
		case "deflate":
			r = &unpacker{src: bufio.NewReader(r), open: func(src *bufio.Reader) (io.Reader, error) {
				if h, err := src.Peek(2); err == nil && (uint(h[0])<<8|uint(h[1]))%31 == 0 && h[0]&15 == 8 {
					return zlib.NewReader(src)
				}
				return flate.NewReader(src), nil
			}}
		}
	}
	return r
}

// countedBody turns "unexpected EOF" into an error that says how much arrived.
type countedBody struct {
	r         io.Reader
	got, want int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.got += int64(n)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = cutOff{b.got, b.want}
	}
	return n, err
}

// unpacker starts decompressing at the first read, so an empty body stays empty.
type unpacker struct {
	src  *bufio.Reader
	open func(*bufio.Reader) (io.Reader, error)
	r    io.Reader
}

func (u *unpacker) Read(p []byte) (int, error) {
	if u.r == nil {
		if _, err := u.src.Peek(1); err != nil {
			return 0, err
		}
		r, err := u.open(u.src)
		if err != nil {
			return 0, wrapDecoding(err)
		}
		u.r = r
	}
	n, err := u.r.Read(p)
	if err != nil && err != io.EOF {
		err = wrapDecoding(err)
	}
	return n, err
}

// wrapDecoding marks bad data; errors of the connection keep their own type.
func wrapDecoding(err error) error {
	var cut cutOff
	var op *net.OpError
	if errors.As(err, &cut) || errors.As(err, &op) {
		return err
	}
	return decodingError{err}
}
