// Command worker runs background jobs on River: notifications, photo checks,
// auto-live, plan expiry and renewals, availability checks, alerts, exports
// and retention. Heavy work never runs in the API's request path.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/platform/config"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/telemetry"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("worker stopped", "err", err)
		os.Exit(1)
	}
}

// started is taken as the program's packages initialise: start-up time is
// counted from here to the moment jobs are being worked.
var started = time.Now()

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	d, err := app.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer d.Pool.Close()
	defer d.KV.Close()
	a, err := app.New(ctx, d)
	if err != nil {
		return err
	}
	a.Watch(ctx)
	if cfg.PprofAddr != "" {
		// The same internal port as the API: the queue, pool and runtime
		// gauges of the process that runs the jobs, and its profiles.
		telemetry.ServeInternal(ctx, cfg.PprofAddr, a.Metrics)
	}
	workers, periodic, _ := a.Workers()
	client, err := jobs.NewWorker(d.Pool, workers, periodic)
	if err != nil {
		return err
	}
	// Jobs added by the worker itself go through the working client.
	d.Jobs = client
	if err := client.Start(ctx); err != nil {
		return err
	}
	slog.Info("worker started", "version", cfg.Version, "built", config.BuildVersion(), "startup_ms", time.Since(started).Milliseconds())
	for _, p := range cfg.ProvidersLater {
		slog.Warn("a service is set aside for later: what depends on it answers that it is not available", "service", p)
	}
	if b := config.BuildVersion(); b != cfg.Version {
		slog.Warn("BM_VERSION is not the version this binary was built as", "version", cfg.Version, "built", b)
	}
	// The signal starts a graceful stop: no new jobs are taken, and running
	// ones have jobs.StopGrace to finish before they are cancelled.
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), jobs.StopGrace+10*time.Second)
	defer cancel()
	return client.Stop(stopCtx)
}
