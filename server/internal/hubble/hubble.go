// Package hubble follows the network flows that Cilium sees, through its relay (observer.Observer/GetFlows). Port of
// app/providers/hubble.py.
//
// gRPC is an HTTP/2 request whose bodies are length-prefixed messages, and we need a few fields of two message types, so this
// reads them itself instead of adding gRPC, protobuf and generated code. The numbers are the ones of the fields in Cilium's
// api/v1/observer/observer.proto and api/v1/flow/flow.proto.
package hubble

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/seaburr/picopaas/server/internal/alerts"
)

const (
	method      = "/observer.Observer/GetFlows"
	mostBytes   = 4 << 20 // of one message, which is what gRPC allows
	dropped     = 2       // the verdict
	outbound    = 2       // the direction
	lastSecond  = 253402300799
	flowsPrefix = "/app-" // pods named app-..., in any namespace
)

var (
	namespace = regexp.MustCompile(`^app-(\d+)$`)
	internet  = []uint64{2, 9, 10} // reserved identities: world, world-ipv4, world-ipv6
	errBroken = errors.New("hubble: a message is broken")
)

// fields calls f for each field of a message, with the number of a varint or the bytes of anything else.
func fields(b []byte, f func(field, n uint64, data []byte) error) error {
	for len(b) > 0 {
		key, size := binary.Uvarint(b)
		if size <= 0 {
			return errBroken
		}
		b = b[size:]
		var n uint64
		var data []byte
		switch key & 7 {
		case 0:
			if n, size = binary.Uvarint(b); size <= 0 {
				return errBroken
			}
			b = b[size:]
		case 1, 5:
			size = map[uint64]int{1: 8, 5: 4}[key&7]
			if size > len(b) {
				return errBroken
			}
			data, b = b[:size], b[size:]
		case 2:
			length, size := binary.Uvarint(b)
			if size <= 0 || length > uint64(len(b)-size) {
				return errBroken
			}
			data, b = b[size:size+int(length)], b[size+int(length):]
		default:
			return errBroken
		}
		if err := f(key>>3, n, data); err != nil {
			return err
		}
	}
	return nil
}

func number(b []byte, field, n uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(b, field<<3), n)
}

func message(b []byte, field uint64, data []byte) []byte {
	return append(binary.AppendUvarint(binary.AppendUvarint(b, field<<3|2), uint64(len(data))), data...)
}

// request asks for new flows as they happen: TCP connections that pods of apps open, and what a policy dropped of theirs.
// Hubble can't be asked for flows to the internet only, because it knows most of those by the address ranges in our policies;
// flow checks that.
func request() []byte {
	common := message(message(nil, 2, []byte(flowsPrefix)), 30, []byte{outbound}) // source_pod, traffic_direction
	opened := message(slices.Clone(common), 12, []byte("tcp"))                    // protocol
	opened = message(message(opened, 15, []byte{0}), 23, number(nil, 2, 1))       // reply, tcp_flags: SYN
	refused := message(slices.Clone(common), 5, []byte{dropped})                  // verdict
	return message(message(number(nil, 3, 1), 6, opened), 6, refused)             // follow, whitelist
}

// flow reads a flow. It returns nil for one that doesn't count: only what an app sends to the internet does, and of that only
// new connections and what was dropped.
func flow(b []byte) (*alerts.Flow, error) {
	var out alerts.Flow
	var verdict uint64
	var tcp, syn, ack, world bool
	err := fields(b, func(field, n uint64, data []byte) error {
		switch field {
		case 1: // time
			return fields(data, func(field, n uint64, _ []byte) error {
				if field == 1 && n <= lastSecond {
					out.At = time.Unix(int64(n), 0).UTC()
				}
				return nil
			})
		case 2:
			verdict = n
		case 5: // IP
			return fields(data, func(field, _ uint64, data []byte) error {
				if field == 2 {
					out.Host = string(data)
				}
				return nil
			})
		case 6: // l4: TCP or UDP
			return fields(data, func(protocol, _ uint64, data []byte) error {
				if protocol > 2 {
					return nil
				}
				tcp = protocol == 1
				return fields(data, func(field, n uint64, data []byte) error {
					if field == 2 && n < 1<<16 {
						out.Port = int(n)
					}
					if field != 3 || !tcp {
						return nil
					}
					return fields(data, func(flag, on uint64, _ []byte) error {
						syn, ack = syn || flag == 2 && on == 1, ack || flag == 5 && on == 1
						return nil
					})
				})
			})
		case 8: // source
			return fields(data, func(field, _ uint64, data []byte) error {
				if m := namespace.FindSubmatch(data); field == 3 && m != nil {
					out.App, _ = strconv.ParseInt(string(m[1]), 10, 64)
				}
				return nil
			})
		case 9: // destination
			return fields(data, func(field, n uint64, data []byte) error {
				world = world || field == 2 && slices.Contains(internet, n) || field == 4 && string(data) == "reserved:world"
				return nil
			})
		}
		return nil
	})
	out.Dropped = verdict == dropped
	if err != nil || out.App == 0 || out.Host == "" || out.At.IsZero() || !world || !out.Dropped && !(syn && !ack) {
		return nil, err
	}
	return &out, nil
}

// Relay is a Hubble relay.
type Relay struct {
	url  string
	http *http.Client
}

// New connects to host:port without TLS, which is how the relay listens inside the cluster.
func New(address string) *Relay {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	return &Relay{"http://" + address + method, &http.Client{Transport: &http.Transport{Protocols: &p, ResponseHeaderTimeout: 20 * time.Second,
		HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second}}}}
}

// Follow calls up once the relay answers and then add for each flow, until ctx ends or the relay stops. There is always an error.
func (r *Relay) Follow(ctx context.Context, up func(), add func(alerts.Flow)) error {
	ask := request()
	body := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(ask))), ask...)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/grpc+proto")
	req.Header.Set("Te", "trailers")
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if status := resp.Header.Get("Grpc-Status"); resp.StatusCode != http.StatusOK || status != "" && status != "0" {
		return fmt.Errorf("hubble: the relay refused (HTTP %d, gRPC %q)", resp.StatusCode, status)
	}
	up()
	in := bufio.NewReader(resp.Body)
	for {
		var head [5]byte // compressed or not, and the length
		if _, err := io.ReadFull(in, head[:]); err == io.EOF {
			return fmt.Errorf("hubble: the relay ended the stream (gRPC %q)", resp.Trailer.Get("Grpc-Status"))
		} else if err != nil {
			return err
		}
		size := binary.BigEndian.Uint32(head[1:])
		if head[0] != 0 || size > mostBytes {
			return errBroken
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(in, data); err != nil {
			return err
		}
		if err := fields(data, func(field, _ uint64, data []byte) error {
			if field != 1 { // the state of a node, or lost events
				return nil
			}
			if f, err := flow(data); err == nil && f != nil { // one broken flow doesn't matter
				add(*f)
			}
			return nil
		}); err != nil {
			return err
		}
	}
}

const (
	firstWait, lastWait = time.Second, time.Minute // before another try
	askLeader           = 30 * time.Second
)

var errNotLeading = errors.New("another process leads now")

// Feed counts what the relay reports, in the one process that does the background work.
type Feed struct {
	Counts *alerts.Flows
	Relay  *Relay
	up     atomic.Bool
}

// Up reports whether flows are coming in.
func (f *Feed) Up() bool { return f.up.Load() }

// Run follows the relay until ctx ends, whenever this process leads. It says once that the relay is gone and once that it's back.
func (f *Feed) Run(ctx context.Context, leads func(context.Context) bool) {
	wait, down := firstWait, false
	for ctx.Err() == nil {
		if !leads(ctx) {
			sleep(ctx, askLeader)
			continue
		}
		err := f.follow(ctx, leads, func() {
			if f.up.Store(true); down {
				slog.Info("the network flows are back")
			}
			wait, down = firstWait, false
		})
		f.up.Store(false)
		if ctx.Err() != nil || errors.Is(err, errNotLeading) {
			continue
		}
		if !down {
			slog.Warn("there are no network flows; trying until there are", "err", err)
		}
		down = true
		sleep(ctx, time.Duration(float64(wait)*(0.5+rand.Float64()/2)))
		wait = min(2*wait, lastWait)
	}
}

func (f *Feed) follow(ctx context.Context, leads func(context.Context) bool, up func()) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go func() {
		for sleep(ctx, askLeader) {
			if !leads(ctx) {
				stop(errNotLeading)
			}
		}
	}()
	err := f.Relay.Follow(ctx, up, f.Counts.Add)
	return cmp.Or(context.Cause(ctx), err)
}

// sleep returns false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
