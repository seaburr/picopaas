// Command api is the PicoPaaS API server in Go. It is unfinished: it refuses to start outside ENVIRONMENT=dev until every
// route is ported and the parity run passes (docs/design/go-rewrite.md).
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/httpapi"
	"github.com/seaburr/picopaas/server/internal/reconciler"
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
	box, err := fernet.New(cfg.FernetKey, cfg.FernetOld...)
	if err != nil {
		return err
	}
	deps, cluster, err := services(cfg)
	if err != nil {
		return err
	}
	work := reconciler.New(cfg, db, box, deps)
	api, err := httpapi.New(cfg, db, root, work, cluster)
	if err != nil {
		return err
	}
	if cfg.Work.Reconciler {
		if err := work.Prepare(ctx, os.Getenv); err != nil {
			return err
		}
		slog.Info("the reconciler is running")
		wait := work.Start(ctx) // until ctx ends
		defer wait()            // before the database is closed
		defer stop()
	}
	at, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: api, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(at) }()
	slog.Info("listening", "addr", at.Addr().String()) // with port 0, this is the one that was free
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	quit, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(quit)
}
