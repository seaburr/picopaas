// Command load sends one GET over and over on n connections and prints throughput and latency. Used by bench.sh.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

func main() {
	url := flag.String("url", "", "URL to GET")
	n := flag.Int("n", 16, "connections")
	d := flag.Duration("d", 5*time.Second, "duration")
	body := flag.String("post", "", "POST this JSON instead")
	var headers list
	flag.Var(&headers, "H", "header, Name: value (repeatable)")
	flag.Parse()

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: *n, DisableCompression: true}, Timeout: 30 * time.Second}
	var mu sync.Mutex
	var all []time.Duration
	codes := map[int]int{}
	var wg sync.WaitGroup
	start := time.Now()
	for range *n {
		wg.Go(func() {
			var mine []time.Duration
			seen := map[int]int{}
			for time.Since(start) < *d {
				method := "GET"
				if *body != "" {
					method = "POST"
				}
				r, err := http.NewRequest(method, *url, strings.NewReader(*body))
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(1)
				}
				r.Header.Set("Content-Type", "application/json")
				for _, h := range headers {
					k, v, _ := strings.Cut(h, ": ")
					r.Header.Set(k, v)
				}
				t := time.Now()
				resp, err := client.Do(r)
				if err != nil {
					seen[0]++
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				mine = append(mine, time.Since(t))
				seen[resp.StatusCode]++
			}
			mu.Lock()
			defer mu.Unlock()
			all = append(all, mine...)
			for c, k := range seen {
				codes[c] += k
			}
		})
	}
	wg.Wait()
	secs := time.Since(start).Seconds()
	if len(all) == 0 {
		fmt.Fprintln(os.Stderr, "no request got an answer")
		os.Exit(1)
	}
	slices.Sort(all)
	ms := func(p float64) float64 { return float64(all[int(p*float64(len(all)-1))].Microseconds()) / 1000 }
	_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"requests": len(all), "rps": float64(len(all)) / secs,
		"p50_ms": ms(.5), "p95_ms": ms(.95), "p99_ms": ms(.99), "codes": codes})
}

type list []string

func (l *list) String() string     { return strings.Join(*l, ", ") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }
