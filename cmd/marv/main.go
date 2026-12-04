package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/control"
	"github.com/mwpastore/marv/internal/dashboard"
	"github.com/mwpastore/marv/internal/proxy"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

// version may be set at build time via -ldflags "-X main.version=...".
var version = ""

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "marv error: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("marv", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		configPath      = fs.String("config", "marv.yaml", "path to marv YAML configuration file")
		validateOnly    = fs.Bool("validate", false, "validate configuration and exit")
		allowMissingEnv = fs.Bool("allow-missing-env", false, "substitute placeholders for missing ${env.VAR} (only permitted with -validate)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *allowMissingEnv && !*validateOnly {
		return errors.New("-allow-missing-env is only permitted together with -validate")
	}

	cfg, err := config.LoadFile(*configPath, config.LoadOptions{AllowMissingEnv: *allowMissingEnv})
	if err != nil {
		return fmt.Errorf("config error: %w", err)
	}
	if *validateOnly {
		fmt.Fprintf(stdout, "config %s is valid (%d providers, %d virtual keys, %d routing rules)\n",
			*configPath, len(cfg.Providers), len(cfg.VirtualKeys), len(cfg.Routing.Rules))
		return nil
	}
	if cfg.HasPlaceholderEnv {
		return errors.New("refusing to serve configuration containing placeholder environment variables")
	}

	logger := newLogger(cfg.Telemetry.LogLevel, stdout)
	slog.SetDefault(logger)

	for _, warn := range cfg.UnimplementedWarnings() {
		logger.Warn("unimplemented config section", "detail", warn)
	}

	cat, err := catalog.New(cfg, logger)
	if err != nil {
		return fmt.Errorf("initialize catalog: %w", err)
	}

	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		return fmt.Errorf("initialize router: %w", err)
	}
	rt.SetLogger(logger)

	tel := telemetry.New(cfg.Telemetry, logger)
	tel.Registry().MustRegister(router.NewStateCollector(rt))
	mgr, err := control.NewManager(cfg, rt, cat, tel)
	if err != nil {
		return fmt.Errorf("initialize control plane: %w", err)
	}
	srv := proxy.New(rt, cat, tel)
	srv.SetControlManager(mgr)

	if cfg.Dashboard.Enabled {
		dash, err := dashboard.New(cfg.Dashboard, cat, rt, tel, mgr, logger)
		if err != nil {
			return fmt.Errorf("initialize admin dashboard: %w", err)
		}
		dash.SetBuildVersion(version)
		srv.SetDashboard(dash)
		logger.Info("admin dashboard enabled", "base_url", cfg.Dashboard.BaseURL, "session_ttl", cfg.Dashboard.SessionTTL.Duration.String())
	}

	// Perform initial discovery & health check sweep before serving readyz=200.
	initCtx, cancelInit := context.WithTimeout(ctx, 10*time.Second)
	cat.RefreshAll(initCtx)
	cancelInit()
	cat.StartPolling(ctx, 30*time.Second)

	// ReadTimeout bounds total request body read duration against slow-body trickling
	// while WriteTimeout stays 0 so long-running SSE streams are never killed.
	dataHTTP := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           srv.DataHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
	}
	adminHTTP := &http.Server{
		Addr:              cfg.Server.AdminListen,
		Handler:           srv.AdminHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		logger.Info("marv data plane listening", "addr", cfg.Server.Listen)
		if err := dataHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("data plane: %w", err)
		}
	}()
	go func() {
		logger.Info("marv admin plane listening", "addr", cfg.Server.AdminListen)
		if err := adminHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("admin plane: %w", err)
		}
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		logger.Error("server error", "error", err)
		serveErr = err
	}

	shutdown(logger, tel, shutdownDrainTimeout, telemetryFlushTimeout, dataHTTP, adminHTTP)

	return serveErr
}

const (
	shutdownDrainTimeout  = 15 * time.Second
	telemetryFlushTimeout = 5 * time.Second
)

// shutdown drains the listeners, then flushes queued trace spans. The flush gets its own
// deadline: draining long SSE streams can use all of the drain budget, and a shared,
// already-expired context would skip the flush entirely.
func shutdown(logger *slog.Logger, tel *telemetry.Collector, drain, flush time.Duration, servers ...*http.Server) {
	shutCtx, cancelShut := context.WithTimeout(context.Background(), drain)
	defer cancelShut()
	for _, srv := range servers {
		_ = srv.Shutdown(shutCtx)
	}
	telCtx, cancelTel := context.WithTimeout(context.Background(), flush)
	defer cancelTel()
	if err := tel.Shutdown(telCtx); err != nil {
		logger.Warn("otlp trace flush incomplete at shutdown", "error", err)
	}
}

func newLogger(level string, w io.Writer) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl}))
}
