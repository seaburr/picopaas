package hubble

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seaburr/picopaas/server/internal/alerts"
)

type golden struct {
	Request string
	Cases   []struct {
		Raw  string
		Flow *alerts.Flow
	}
}

func read(t testing.TB) (g golden) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/flows.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLikePython(t *testing.T) {
	g := read(t)
	if got := hex.EncodeToString(request()); got != g.Request {
		t.Errorf("asks for\n%s, want\n%s", got, g.Request)
	}
	counted := 0
	for _, c := range g.Cases {
		got, err := flow(unhex(t, c.Raw))
		if got != nil {
			got.At = got.At.UTC()
			counted++
		}
		if c.Flow != nil {
			c.Flow.At = c.Flow.At.UTC()
		}
		if !reflect.DeepEqual(got, c.Flow) {
			t.Errorf("%s is %+v (%v), want %+v", c.Raw, got, err, c.Flow)
		}
	}
	if counted < 50 {
		t.Error("only", counted, "flows count")
	}
}

// FuzzFlow: whatever the relay sends, reading it ends, and what counts is complete.
func FuzzFlow(f *testing.F) {
	for _, c := range read(f).Cases {
		f.Add(unhex(f, c.Raw))
	}
	f.Add([]byte{0x0a, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01})
	f.Fuzz(func(t *testing.T, b []byte) {
		x, err := flow(b)
		if x != nil && (err != nil || x.App <= 0 || x.Host == "" || x.Port < 0 || x.Port > 65535 || x.At.IsZero() || x.At.Year() > 9999) {
			t.Errorf("%+v, %v", x, err)
		}
	})
}

// relay serves GetFlows without TLS, as Hubble's does.
func relay(t *testing.T, answer http.HandlerFunc) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	srv := &http.Server{Protocols: &p, ReadHeaderTimeout: time.Second, Handler: answer}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	return l.Addr().String()
}

func framed(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(b))), b...)
}

// some returns a flow that counts, inside the message that carries it.
func some(t *testing.T) []byte {
	for _, c := range read(t).Cases {
		if c.Flow != nil {
			return framed(message(nil, 1, unhex(t, c.Raw)))
		}
	}
	t.Fatal("no flow counts")
	return nil
}

func TestFollow(t *testing.T) {
	one := some(t)
	send := func(parts ...[]byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			asked, _ := io.ReadAll(r.Body)
			if r.ProtoMajor != 2 || r.URL.Path != method || r.Header.Get("Te") != "trailers" || !slices.Equal(asked, framed(request())) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Trailer", "Grpc-Status")
			for _, p := range parts {
				_, _ = w.Write(p)
			}
			w.Header().Set("Grpc-Status", "14")
		}
	}
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		flows  int
		up     bool
		says   string
	}{
		"flows, then the end":  {send(framed(number(nil, 2, 1)), one, framed(message(nil, 1, []byte{0xff})), one), 2, true, `ended the stream (gRPC "14")`},
		"cut off in a message": {send(one, one[:20]), 1, true, "unexpected EOF"},
		"cut off in a header":  {send(one, one[:3]), 1, true, "unexpected EOF"},
		"compressed":           {send([]byte{1, 0, 0, 0, 0}), 0, true, "broken"},
		"far too big":          {send([]byte{0, 0xff, 0xff, 0xff, 0xff}), 0, true, "broken"},
		"not a message":        {send(framed([]byte{0xff})), 0, true, "broken"},
		"refused":              {func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Grpc-Status", "7") }, 0, false, `gRPC "7"`},
		"another service":      {http.NotFound, 0, false, "HTTP 404"},
	} {
		flows, up := 0, false
		err := New(relay(t, c.answer)).Follow(t.Context(), func() { up = true }, func(alerts.Flow) { flows++ })
		if flows != c.flows || up != c.up || err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %d flows, up %v, %v", name, flows, up, err)
		}
	}
	if err := New("127.0.0.1:1").Follow(t.Context(), nil, nil); err == nil {
		t.Error("followed nothing")
	}
	if err := New("\x7f").Follow(t.Context(), nil, nil); err == nil {
		t.Error("followed a broken address")
	}
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never:", what)
		}
	}
}

// TestFeed: a relay that goes away is asked again, and stopping doesn't wait for it.
func TestFeed(t *testing.T) {
	one, visits := some(t), atomic.Int64{}
	address := relay(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(one)
		if visits.Add(1) == 1 {
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	f := &Feed{Counts: alerts.NewFlows(), Relay: New(address)}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan bool)
	go func() {
		f.Run(ctx, func(context.Context) bool { return true })
		close(done)
	}()
	until(t, "the second connection", func() bool { return f.Counts.Seen().Flows == 2 && f.Up() })
	stop()
	<-done
	if f.Up() || visits.Load() != 2 {
		t.Error("up after the end, or", visits.Load(), "visits")
	}

	// one that doesn't lead asks nothing
	ctx, stop = context.WithCancel(t.Context())
	asked := atomic.Bool{}
	done = make(chan bool)
	go func() {
		f.Run(ctx, func(context.Context) bool { asked.Store(true); return false })
		close(done)
	}()
	until(t, "the question who leads", asked.Load)
	stop()
	<-done
	if visits.Load() != 2 {
		t.Error("followed without leading")
	}
}
