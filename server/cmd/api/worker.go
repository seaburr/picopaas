package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/seaburr/picopaas/server/internal/config"
	"github.com/seaburr/picopaas/server/internal/fernet"
	"github.com/seaburr/picopaas/server/internal/httpapi"
	"github.com/seaburr/picopaas/server/internal/kaisen"
	"github.com/seaburr/picopaas/server/internal/reconciler"
	"github.com/seaburr/picopaas/server/internal/store"
)

// lastTurn is how long a turn may go on when the pod is told to stop. Kubernetes gives it 30 seconds.
const lastTurn = 20 * time.Second

// newWorker makes the worker that builds apps. It deploys through the API's own code, so the same rules hold for it.
func newWorker(cfg *config.Config, db *store.DB, box *fernet.Box, work *reconciler.Reconciler, api *httpapi.Server, out httpapi.Outside) *kaisen.Worker {
	return &kaisen.Worker{
		Config: cfg, Settings: work.Settings(), DB: db, Box: box, Model: out.Model, GitHub: out.GitHub,
		Previews:  kaisen.LivePreviews{DB: db, Domain: cfg.AppDomain},
		Registry:  func() kaisen.Registry { return &kaisen.PublicRegistries{} },
		Deploy:    func(ctx context.Context, b *kaisen.Build) (int64, bool, error) { return api.DeployBuild(ctx, b, false) },
		Heartbeat: os.Getenv("KAISEN_HEARTBEAT_FILE"),
	}
}

// build runs the worker until ctx ends.
func build(ctx context.Context, w *kaisen.Worker) {
	slog.Info("the worker is running")
	w.Run(ctx, lastTurn)
	slog.Info("the worker has stopped")
}

// alive is for the pod's liveness probe: it fails when the worker hasn't said for a while that it's alive.
func alive() error {
	at, err := kaisen.LastBeat(os.Getenv("KAISEN_HEARTBEAT_FILE"))
	if err == nil && time.Since(at) > 2*time.Minute {
		err = errors.New("the worker's last sign of life was at " + at.Format(time.RFC3339))
	}
	return err
}
