// Command api is the PicoPaaS API server in Go. It is unfinished: it refuses to start outside ENVIRONMENT=dev until every
// route is ported and the parity run passes (docs/design/go-rewrite.md).
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/httpapi"
	"github.com/seaburr/picopaas/server/internal/netsafe"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/registry"
	"github.com/seaburr/picopaas/server/internal/store"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8000", "listen address")
	static := flag.String("static", "static", "directory of the built frontend")
	flag.Parse()
	if err := run(*addr, *static); err != nil {
		slog.Error("the server stopped", "err", err)
		os.Exit(1)
	}
}

func run(addr, static string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	if !cfg.Dev {
		return errors.New("the Go server is not finished; it only runs with ENVIRONMENT=dev")
	}
	db, err := store.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	root, err := os.OpenRoot(static)
	if err != nil {
		slog.Info("no built frontend; serving the API only", "dir", static)
		root = nil
	}
	api, err := httpapi.New(cfg, db, root)
	if err != nil {
		return err
	}
	if cfg.Work.Reconciler {
		wait, err := work(ctx, cfg, db)
		if err != nil {
			return err
		}
		defer wait() // before the database is closed
		defer stop()
	}
	srv := &http.Server{Addr: addr, Handler: api, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	slog.Info("listening", "addr", addr)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	quit, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(quit)
}

// work starts the reconciler, which runs until ctx ends; wait returns when it has finished what it was doing.
func work(ctx context.Context, cfg *config.Config, db *store.DB) (wait func(), err error) {
	box, err := fernet.New(cfg.FernetKey, cfg.FernetOld...)
	if err != nil {
		return nil, err
	}
	deps, err := reconciler.Services(cfg, os.Getenv)
	if err != nil {
		return nil, err
	}
	deps.Images = registry.NewClient(&netsafe.Dialer{})
	r := reconciler.New(cfg, db, box, deps)
	if err := r.Prepare(ctx, os.Getenv); err != nil {
		return nil, err
	}
	slog.Info("the reconciler is running")
	return r.Start(ctx), nil
}
