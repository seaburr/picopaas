// Command api is PicoPaaS in Go. Without a command it's the API server and the reconciler; "worker" builds apps for Kaisen,
// "worker-alive" is the liveness probe of that, "migrate" updates the database's tables, and "manage" helps when no
// administrator can sign in.
//
// It is unfinished: it refuses to start outside ENVIRONMENT=dev until it has run
// in staging (docs/design/go-rewrite.md).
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
	"github.com/seaburr/picopaas/server/internal/manage"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/store"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8000", "listen address")
	static := flag.String("static", "static", "directory of the built frontend")
	docs := flag.String("docs", "docs", "directory of the guides")
	flag.Parse()
	err := errors.New("unknown command " + flag.Arg(0))
	switch flag.Arg(0) {
	case "", "worker":
		err = run(*addr, *static, *docs, flag.Arg(0) == "worker")
	case "worker-alive":
		err = alive()
	case "migrate":
		err = migrate()
	case "manage":
		if err = admin(flag.Args()[1:]); errors.Is(err, manage.ErrUsage) {
			_, _ = os.Stderr.WriteString(manage.Usage)
			os.Exit(2)
		} else if err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
	}
	if err != nil {
		slog.Error("the server stopped", "err", err)
		os.Exit(1)
	}
}

func configure() (*config.Config, error) {
	cfg, err := config.Load(os.Getenv)
	if err == nil && !cfg.Dev {
		err = errors.New("the Go server is not finished; it only runs with ENVIRONMENT=dev")
	}
	if err == nil {
		slog.SetLogLoggerLevel(cfg.LogLevel)
	}
	return cfg, err
}

// open reads the configuration and connects to the database.
func open(ctx context.Context) (*config.Config, *store.DB, error) {
	cfg, err := configure()
	if err != nil {
		return nil, nil, err
	}
	db, err := store.Open(ctx, cfg)
	return cfg, db, err
}

// migrate brings the database's tables up to date. It runs before a new version of the server starts.
func migrate() error {
	cfg, err := configure()
	if err != nil {
		return err
	}
	ran, err := store.Migrate(context.Background(), cfg)
	slog.Info("migrated", "files", ran)
	return err
}

// admin is the way in when no administrator can sign in.
func admin(args []string) error {
	ctx := context.Background()
	_, db, err := open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	return manage.Run(ctx, db, args, os.Stdout)
}

func run(addr, static, docs string, worker bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, db, err := open(ctx)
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
	deps, out, err := services(cfg)
	if err != nil {
		return err
	}
	work := reconciler.New(cfg, db, box, deps)
	api, err := httpapi.New(cfg, db, root, work, out)
	if err != nil {
		return err
	}
	if api.Docs, err = os.OpenRoot(docs); err != nil {
		slog.Info("no guides; the web app's documentation will be empty", "dir", docs)
		api.Docs = nil
	}
	builder := newWorker(cfg, db, box, work, api, out)
	if worker {
		build(ctx, builder)
		return nil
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
	srv := &http.Server{Handler: handler(api, builder), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 128 << 10}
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
