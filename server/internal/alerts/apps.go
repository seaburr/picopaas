package alerts

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

const (
	TrafficKept  = 24 * time.Hour // how long traffic samples stay
	trafficHours = 6
	proxyGiB     = 2  // sent at least this much ...
	proxyRatio   = 4  // ... and this many times what came in
	busyGiB      = 10 // in and out

	pinnedHours = 3
	edgeSamples = 3 // the first sample may be this late
)

// These are variables because Go would calculate with constants exactly, and Python doesn't.
var (
	pinnedAt    = 0.9  // of the CPU limit
	pinnedShare = 0.95 // of the samples
	coverage    = 0.9  // of the samples that there should be
)

// tools are programs that hide or pass on other people's traffic. Their words must follow each other in one part of an
// image's name: "monitor" isn't "tor".
var tools = []struct {
	name  string
	words []string
}{{"xray", []string{"xray"}}, {"v2ray", []string{"v2ray"}}, {"v2fly", []string{"v2fly"}}, {"sing-box", []string{"sing", "box"}},
	{"shadowsocks", []string{"shadowsocks"}}, {"ss-server", []string{"ss", "server"}}, {"trojan-go", []string{"trojan", "go"}}, {"gost", []string{"gost"}},
	{"hysteria", []string{"hysteria"}}, {"hysteria2", []string{"hysteria2"}}, {"brook", []string{"brook"}}, {"3proxy", []string{"3proxy"}}, {"squid", []string{"squid"}},
	{"tinyproxy", []string{"tinyproxy"}}, {"wireguard", []string{"wireguard"}}, {"wg-easy", []string{"wg", "easy"}}, {"openvpn", []string{"openvpn"}},
	{"tor-relay", []string{"tor", "relay"}}, {"tor-exit", []string{"tor", "exit"}}, {"torproxy", []string{"torproxy"}}, {"tor-proxy", []string{"tor", "proxy"}}}

// Tool returns the program of the list that an image's name says it is, or "". Its registry and tag don't matter.
func Tool(image string) string {
	parts := strings.FieldsFunc(registry.Repository(strings.ToLower(image)), func(r rune) bool { return r == '/' })
	if len(parts) > 1 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		parts = parts[1:]
	}
	for _, part := range parts {
		if part == "tor" {
			return "tor"
		}
		words := strings.FieldsFunc(part, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
		for _, t := range tools {
			for i := 0; i+len(t.words) <= len(words); i++ {
				if slices.Equal(words[i:i+len(t.words)], t.words) {
					return t.name
				}
			}
		}
	}
	return ""
}

func about(kind, severity string, app int64, message string, first, last time.Time, ev ...any) store.Alert {
	return store.Alert{Kind: kind, Severity: severity, Key: fmt.Sprintf("%s:app:%d", kind, app), Message: message, SubjectType: "app", SubjectID: fmt.Sprint(app),
		First: first, Last: last, Evidence: evidence(ev...)}
}

func (w *Watch) images(ctx context.Context, _ store.Time) (out []store.Alert, err error) {
	apps, err := store.Apps(ctx, w.DB, "TRUE ORDER BY id")
	for _, a := range apps {
		if t := Tool(a.Image); t != "" {
			x := about("image_denylist", "medium", a.ID, fmt.Sprintf("App image matches the proxy/anonymizer list (%s).", t), a.CreatedAt.Time, a.CreatedAt.Time, "match", t)
			x.Key += ":" + t
			out = append(out, x)
		}
	}
	return out, err
}

// Moved is what went through an app between two samples of its counters.
type Moved struct {
	At     store.Time
	RX, TX int64
}

// Between turns counters into what was moved. A counter that went back belongs to a new pod, and nobody knows what the old
// one still moved.
func Between(samples []*store.Traffic) []Moved {
	out := []Moved{}
	for i := 1; i < len(samples); i++ {
		a, b := samples[i-1], samples[i]
		if b.RX >= a.RX && b.TX >= a.TX {
			out = append(out, Moved{b.At, b.RX - a.RX, b.TX - a.TX})
		}
	}
	return out
}

func (w *Watch) traffic(ctx context.Context, now store.Time) (out []store.Alert, err error) {
	all, err := store.AllTraffic(ctx, w.DB, now.Ago(trafficHours*time.Hour))
	var by groups[int64, *store.Traffic]
	for _, t := range all {
		by.add(t.App, t)
	}
	for _, app := range by.keys {
		samples := by.of[app]
		var rx, tx int64
		var last time.Time
		for _, m := range Between(samples) {
			if rx, tx = rx+m.RX, tx+m.TX; m.RX+m.TX > 0 {
				last = m.At.Time
			}
		}
		if last.IsZero() {
			continue
		}
		ev := []any{"window_hours", trafficHours, "rx_mib", rx >> 20, "tx_mib", tx >> 20}
		if tx >= proxyGiB<<30 && tx >= proxyRatio*max(rx, 1) {
			out = append(out, about("proxy_traffic", "medium", app, fmt.Sprintf("Outbound traffic is at least %dx inbound over %d hours (%d GiB out).",
				proxyRatio, trafficHours, tx>>30), samples[0].At.Time, last, ev...))
		}
		if rx+tx >= busyGiB<<30 {
			out = append(out, about("high_throughput", "low", app, fmt.Sprintf("%d GiB moved in %d hours (in + out).", (rx+tx)>>30, trafficHours), samples[0].At.Time, last, ev...))
		}
	}
	return out, err
}

// busiest is the CPU that counts for a sample: its busiest pod's, or the pods' average in samples from before that was stored.
func busiest(s *store.AppSample) float64 {
	pods, most, any := map[string][]*float64{}, 0.0, false
	if s.PerPod.String != "" && json.Unmarshal([]byte(s.PerPod.String), &pods) == nil {
		for _, use := range pods {
			if len(use) > 0 && use[0] != nil {
				most, any = max(most, *use[0]), true
			}
		}
	}
	if any {
		return most
	}
	return float64(s.CPUM) / float64(max(s.Pods, 1))
}

// pinned finds apps with a pod at its CPU limit for hours, as miners are. It may be another pod each time.
func (w *Watch) pinned(ctx context.Context, now store.Time) (out []store.Alert, err error) {
	start, every := now.Ago(pinnedHours*time.Hour), w.Config.Work.SampleEvery
	all, err := store.AllSamples(ctx, w.DB, start)
	var by groups[int64, *store.AppSample]
	for _, s := range all {
		by.add(s.App, s)
	}
	enough := func(samples []*store.AppSample, limit float64) (n int, ok bool) {
		for _, s := range samples {
			if busiest(s) >= pinnedAt*limit {
				n++
			}
		}
		return n, float64(n) >= float64(len(samples))*pinnedShare
	}
	need := int(float64(pinnedHours*time.Hour) / float64(every) * coverage)
	for _, id := range by.keys {
		samples := by.of[id]
		if len(samples) < need || samples[0].At.After(start.Add(edgeSamples*every)) {
			continue
		}
		if _, ok := enough(samples, config.OwnerCPUMinM); !ok { // no limit is lower
			continue
		}
		a, bad := store.FindApp(ctx, w.DB, "id = ?", id)
		if bad != nil {
			return out, bad
		}
		if a == nil {
			continue
		}
		limit := w.Limits.Effective(ctx, a).CPULimitM
		if n, ok := enough(samples, float64(limit)); ok {
			out = append(out, about("cpu_pinned", "medium", id, fmt.Sprintf("A pod was pinned at %d%% or more of its CPU limit for %d hours.", int(pinnedAt*100), pinnedHours),
				samples[0].At.Time, samples[len(samples)-1].At.Time, "window_hours", pinnedHours, "samples", len(samples), "pinned_samples", n, "cpu_limit_m", limit))
		}
	}
	return out, err
}
