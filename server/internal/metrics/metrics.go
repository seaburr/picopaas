// Package metrics counts requests and writes numbers for Prometheus (GET /metrics). It replaces prometheus_client: the server
// needs a counter, a histogram and some gauges, and the text format is a few lines for each. Port of app/metrics.py.
package metrics

import (
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ContentType is the text format's.
const ContentType = "text/plain; version=1.0.0; charset=utf-8"

// buckets of the durations, in seconds.
var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

type (
	call struct{ method, path, status string }
	kind struct{ method, path string }
	took struct {
		counts [12]int64 // per bucket, and the last for everything slower
		sum    float64
		since  time.Time
	}
	seen struct {
		n     int64
		since time.Time
	}
)

// Requests counts what the server answers. The zero value is ready.
type Requests struct {
	mu     sync.Mutex
	active int
	calls  map[call]*seen
	times  map[kind]*took
}

var methods = []string{"DELETE", "GET", "HEAD", "OPTIONS", "PATCH", "POST", "PUT"}

// Begin counts a request that has come in. The function that it returns is for when it is answered. path has to be the route's
// pattern: with real paths, everyone could make as many series as they like. "" is for a request that no route takes.
func (r *Requests) Begin(method string) (end func(path string, status int)) {
	if !slices.Contains(methods, method) {
		method = "OTHER" // it can be any word
	}
	start := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active++
	return func(path string, status int) {
		if path == "" {
			path = "unmatched"
		}
		now := time.Now()
		r.mu.Lock()
		defer r.mu.Unlock()
		r.active--
		if r.calls == nil {
			r.calls, r.times = map[call]*seen{}, map[kind]*took{}
		}
		c := call{method, path, strconv.Itoa(status)}
		if r.calls[c] == nil {
			r.calls[c] = &seen{since: now}
		}
		r.calls[c].n++
		k := kind{method, path}
		t := r.times[k]
		if t == nil {
			t = &took{since: now}
			r.times[k] = t
		}
		s := now.Sub(start).Seconds()
		i, _ := slices.BinarySearch(buckets, s)
		t.counts[i]++
		t.sum += s
	}
}

// Gauge is a number that is asked for when somebody reads the metrics.
type Gauge struct {
	Name, Help string
	Label      string // of the values, or "" for a single one
	Values     []Value
}

// Value is one of a gauge's numbers.
type Value struct {
	Label string
	N     int
}

// Write writes all numbers in the text format.
func (r *Requests) Write(w io.Writer, gauges []Gauge) error {
	var b strings.Builder
	head := func(name, kind, help string) { fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind) }
	r.mu.Lock()
	calls := slices.SortedFunc(maps.Keys(r.calls), func(x, y call) int {
		return strings.Compare(x.path+" "+x.method+" "+x.status, y.path+" "+y.method+" "+y.status)
	})
	kinds := slices.SortedFunc(maps.Keys(r.times), func(x, y kind) int { return strings.Compare(x.path+" "+x.method, y.path+" "+y.method) })
	const total, seconds = "picopaas_http_requests_total", "picopaas_http_request_duration_seconds"
	labels := func(c call) string {
		return fmt.Sprintf(`{method="%s",path="%s",status="%s"}`, c.method, quoted(c.path), c.status)
	}
	head(total, "counter", "HTTP requests handled")
	for _, c := range calls {
		fmt.Fprintf(&b, "%s%s %s\n", total, labels(c), number(float64(r.calls[c].n)))
	}
	head("picopaas_http_requests_created", "gauge", "HTTP requests handled")
	for _, c := range calls {
		fmt.Fprintf(&b, "picopaas_http_requests_created%s %s\n", labels(c), at(r.calls[c].since))
	}
	head(seconds, "histogram", "HTTP request latency")
	for _, k := range kinds {
		t, sum := r.times[k], int64(0)
		who := fmt.Sprintf(`method="%s",path="%s"`, k.method, quoted(k.path))
		for i, n := range t.counts {
			sum += n
			most := math.Inf(1)
			if i < len(buckets) {
				most = buckets[i]
			}
			fmt.Fprintf(&b, "%s_bucket{le=\"%s\",%s} %s\n", seconds, number(most), who, number(float64(sum)))
		}
		fmt.Fprintf(&b, "%s_count{%s} %s\n%s_sum{%s} %s\n", seconds, who, number(float64(sum)), seconds, who, number(t.sum))
	}
	head(seconds+"_created", "gauge", "HTTP request latency")
	for _, k := range kinds {
		fmt.Fprintf(&b, "%s_created{method=\"%s\",path=\"%s\"} %s\n", seconds, k.method, quoted(k.path), at(r.times[k].since))
	}
	gauges = append([]Gauge{{Name: "picopaas_http_requests_in_flight", Help: "HTTP requests being handled", Values: []Value{{N: r.active}}}}, gauges...)
	r.mu.Unlock()
	for _, g := range gauges {
		head(g.Name, "gauge", g.Help)
		for _, v := range g.Values {
			who := ""
			if g.Label != "" {
				who = fmt.Sprintf(`{%s="%s"}`, g.Label, quoted(v.Label))
			}
			fmt.Fprintf(&b, "%s%s %s\n", g.Name, who, number(float64(v.N)))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

var quotes = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func quoted(s string) string { return quotes.Replace(s) }

func at(t time.Time) string { return number(float64(t.UnixNano()) / 1e9) }

// number writes 3 as 3.0, as Python does.
func number(x float64) string {
	s := strconv.FormatFloat(x, 'g', -1, 64)
	if !strings.ContainsAny(s, ".eI") {
		s += ".0"
	}
	return s
}
