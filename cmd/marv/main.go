package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mwpastore/marv/internal/catalog"
	"github.com/mwpastore/marv/internal/config"
	"github.com/mwpastore/marv/internal/proxy"
	"github.com/mwpastore/marv/internal/router"
	"github.com/mwpastore/marv/internal/telemetry"
)

func main() {
	var (
		configPath      = flag.String("config", "marv.yaml", "path to marv YAML configuration file")
		validateOnly    = flag.Bool("validate", false, "validate configuration and exit")
		allowMissingEnv = flag.Bool("allow-missing-env", false, "substitute placeholders for missing ${env.VAR} (useful with -validate)")
	)
	flag.Parse()

	cfg, err := config.LoadFile(*configPath, config.LoadOptions{AllowMissingEnv: *allowMissingEnv})
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}
	if *validateOnly {
		fmt.Printf("config %s is valid (%d providers, %d virtual keys, %d routing rules)\n",
			*configPath, len(cfg.Providers), len(cfg.VirtualKeys), len(cfg.Routing.Rules))
		return
	}

	logger := newLogger(cfg.Telemetry.LogLevel)
	slog.SetDefault(logger)

	cat, err := catalog.New(cfg, logger)
	if err != nil {
		logger.Error("failed to initialize catalog", "error", err)
		os.Exit(1)
	}

	rt, err := router.New(cfg, cat, nil)
	if err != nil {
		logger.Error("failed to initialize router", "error", err)
		os.Exit(1)
	}

	tel := telemetry.New(cfg.Telemetry, logger)
	srv := proxy.New(rt, cat, tel)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Perform initial discovery & health check sweep before serving readyz=200.
	initCtx, cancelInit := context.WithTimeout(ctx, 10*time.Second)
	cat.RefreshAll(initCtx)
	cancelInit()
	cat.StartPolling(ctx, 30*time.Second)

	dataHTTP := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           srv.DataHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	adminHTTP := &http.Server{
		Addr:              cfg.Server.AdminListen,
		Handler:           srv.AdminHandler(),
		ReadHeaderTimeout: 10 * time.Second,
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

	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		logger.Error("server error", "error", err)
	}

	shutCtx, cancelShut := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelShut()
	_ = dataHTTP.Shutdown(shutCtx)
	_ = adminHTTP.Shutdown(shutCtx)
}

func newLogger(level string) *slog.Logger {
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
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
