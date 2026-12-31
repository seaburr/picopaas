package servicetest

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/seaburr/picopaas/server/internal/kaisen"
)

// Work does one job of the worker with the test's previews and package registry. Its waits only move its clock.
func (r Remote) Work(ctx context.Context, w *kaisen.Worker, job string) (busy bool, err error) {
	var how struct{ Wait float64 }
	if err := r.ask(ctx, "worker", "begin", &how); err != nil {
		return false, err
	}
	var slept time.Duration
	one := &kaisen.Worker{Config: w.Config, Settings: w.Settings, DB: w.DB, Box: w.Box, Model: w.Model, GitHub: w.GitHub, Deploy: w.Deploy,
		Previews: remotePreviews{r}, Registry: func() kaisen.Registry { return remoteRegistry{r} }}
	one.Wait = time.Duration(how.Wait * float64(time.Second))
	one.Now = func() time.Time { return time.Now().Add(slept) }
	one.Sleep = func(ctx context.Context, d time.Duration) error {
		slept += d
		return r.ask(ctx, "worker", "sleep", nil, d.Seconds())
	}
	switch job {
	case "step":
		return one.Step(ctx)
	case "sweep":
		return false, kaisen.Sweep(ctx, w.DB, w.Config.Patience, time.Now())
	case "trim":
		return false, kaisen.Trim(ctx, w.DB, time.Now())
	}
	return false, errors.New("the worker has no job " + job)
}

type remotePreviews struct{ r Remote }

func (p remotePreviews) Status(ctx context.Context, app int64) (string, string, error) {
	var out struct{ Status, Host string }
	err := p.r.ask(ctx, "runtime", "status", &out, app)
	return out.Status, out.Host, err
}

func (p remotePreviews) Logs(ctx context.Context, app int64) (out string, err error) {
	return out, p.r.ask(ctx, "runtime", "logs", &out, app)
}

func (p remotePreviews) Probe(ctx context.Context, address string) (int, string) {
	var out struct {
		Code     int
		Location string
	}
	if p.r.ask(ctx, "runtime", "probe", &out, address) != nil {
		return 0, ""
	}
	return out.Code, out.Location
}

func (p remotePreviews) Fetch(ctx context.Context, method, address string, body []byte, header http.Header, most int) *kaisen.Page {
	sent := map[string]string{}
	for k, v := range header {
		sent[k] = v[0]
	}
	var out *struct {
		Status int
		Header map[string][]string
		Body   []byte
	}
	if p.r.ask(ctx, "runtime", "request", &out, method, address, body, sent, most) != nil || out == nil {
		return nil
	}
	page := &kaisen.Page{Status: out.Status, Header: http.Header{}, Body: out.Body}
	for k, all := range out.Header {
		for _, v := range all {
			page.Header.Add(k, v)
		}
	}
	return page
}

type remoteRegistry struct{ r Remote }

func (g remoteRegistry) Look(ctx context.Context, ecosystem, name string) kaisen.Package {
	var out kaisen.Package
	if g.r.ask(ctx, "index", "look", &out, ecosystem, name) != nil {
		out.Status = "unavailable"
	}
	out.Ecosystem, out.Name = ecosystem, name
	return out
}
