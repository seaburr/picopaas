package metrics

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestRequests(t *testing.T) {
	var r Requests
	open := r.Begin("GET")
	r.Begin("GET")("/apps/{app_id}", 200)
	r.Begin("GET")("/apps/{app_id}", 200)
	r.Begin("GET")("/apps/{app_id}", 404)
	for i := range 50 { // no series for made-up methods
		r.Begin(fmt.Sprint("X", i))("", 405)
	}
	r.Begin("POST")("odd \"\\\n", 200)
	var b strings.Builder
	if err := r.Write(&b, []Gauge{{"picopaas_users", "Accounts (not deleted)", "", []Value{{N: 1234567}}}, {"picopaas_database_servers", "Database servers", "type", []Value{{"mysql", 2}, {"psql", 0}}}}); err != nil {
		t.Fatal(err)
	}
	got := regexp.MustCompile(`(_created\{.*\}|_sum\{.*\}) \S+`).ReplaceAllString(b.String(), "$1 T")
	for _, want := range []string{
		"# HELP picopaas_http_requests_total HTTP requests handled\n# TYPE picopaas_http_requests_total counter\n",
		"picopaas_http_requests_total{method=\"GET\",path=\"/apps/{app_id}\",status=\"200\"} 2.0\npicopaas_http_requests_total{method=\"GET\",path=\"/apps/{app_id}\",status=\"404\"} 1.0\n",
		`picopaas_http_requests_total{method="OTHER",path="unmatched",status="405"} 50.0`,
		`picopaas_http_requests_total{method="POST",path="odd \"\\\n",status="200"} 1.0`,
		`picopaas_http_requests_created{method="GET",path="/apps/{app_id}",status="404"} T`,
		`picopaas_http_request_duration_seconds_bucket{le="0.005",method="GET",path="/apps/{app_id}"} 3.0`,
		`picopaas_http_request_duration_seconds_bucket{le="1.0",method="GET",path="/apps/{app_id}"} 3.0`,
		"picopaas_http_request_duration_seconds_bucket{le=\"+Inf\",method=\"GET\",path=\"/apps/{app_id}\"} 3.0\npicopaas_http_request_duration_seconds_count{method=\"GET\",path=\"/apps/{app_id}\"} 3.0\npicopaas_http_request_duration_seconds_sum{method=\"GET\",path=\"/apps/{app_id}\"} T\n",
		"# TYPE picopaas_http_requests_in_flight gauge\npicopaas_http_requests_in_flight 1.0\n",
		"# HELP picopaas_users Accounts (not deleted)\n# TYPE picopaas_users gauge\npicopaas_users 1.234567e+06\n",
		"picopaas_database_servers{type=\"mysql\"} 2.0\npicopaas_database_servers{type=\"psql\"} 0.0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	open("/x", 200)
	b.Reset()
	if err := r.Write(&b, nil); err != nil || !strings.Contains(b.String(), "in_flight 0.0\n") {
		t.Error(err, b.String())
	}
}

func TestAtOnce(t *testing.T) {
	var r Requests
	var all sync.WaitGroup
	for range 20 {
		all.Go(func() {
			for i := range 200 {
				r.Begin("GET")(fmt.Sprint(i%7), 200)
				if i%50 == 0 {
					_ = r.Write(&strings.Builder{}, nil)
				}
			}
		})
	}
	all.Wait()
	n := int64(0)
	for _, c := range r.calls {
		n += c.n
	}
	if n != 4000 || r.active != 0 {
		t.Error(n, r.active)
	}
}

func TestNumbersLikePython(t *testing.T) {
	for x, want := range map[float64]string{0: "0.0", 3: "3.0", 1234567: "1.234567e+06", 1e6: "1e+06", 999999: "999999.0", 12345678901: "1.2345678901e+10", 0.005: "0.005", 2.5: "2.5",
		1767171717.123456: "1.767171717123456e+09", 0.0001234: "0.0001234", 1e-7: "1e-07", math.Inf(1): "+Inf"} {
		if got := number(x); got != want {
			t.Errorf("%v: %s, not %s", x, got, want)
		}
	}
}
