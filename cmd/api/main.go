// Command api serves the BricksMela HTTP API (/v1 for the apps, /admin/v1
// for staff). It is stateless: more instances can run behind the proxy.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/platform/config"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/telemetry"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("api stopped", "err", err)
		os.Exit(1)
	}
}

// started is taken as the program's packages initialise: start-up time is
// counted from here to the first moment requests can be answered.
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
	if cfg.Env != config.Production {
		// Production migrates with the separate migrate command before deploy.
		if err := db.Migrate(ctx, d.Pool); err != nil {
			return err
		}
		if err := app.MigrateJobs(ctx, d.Pool); err != nil {
			return err
		}
	}
	a, err := app.New(ctx, d)
	if err != nil {
		return err
	}
	a.Watch(ctx)
	stopTracing, err := telemetry.SetupTracing(ctx, cfg.OTLPEndpoint, "bricksmela-api", cfg.Version)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           a.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	if cfg.PprofAddr != "" {
		// Profiles and metrics on an internal port only (section 32), never
		// public; VictoriaMetrics scrapes /metrics.
		telemetry.ServeInternal(ctx, cfg.PprofAddr, a.Metrics)
	}
	ln, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return err
	}
	slog.Info("api listening", "addr", cfg.HTTPAddr, "env", cfg.Env, "version", cfg.Version, "built", config.BuildVersion(),
		"startup_ms", time.Since(started).Milliseconds())
	for _, p := range cfg.ProvidersLater {
		slog.Warn("a service is set aside for later: what depends on it answers that it is not available", "service", p)
	}
	if b := config.BuildVersion(); b != cfg.Version {
		slog.Warn("BM_VERSION is not the version this binary was built as", "version", cfg.Version, "built", b)
	}
	// On a stop signal: not ready at once, then requests in flight finish.
	err = a.Serve(ctx, srv, ln, cfg.ShutdownDrain, 20*time.Second)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	closing, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.Close(closing)
	_ = stopTracing(closing)
	return err
}
