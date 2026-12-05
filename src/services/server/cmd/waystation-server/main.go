package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"waystation.dev/server/internal"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "registration-code" {
		os.Exit(internal.RunRegistrationCodeCLI(context.Background(), os.Args[2:], os.Stdout, os.Stderr))
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := internal.LoadConfig()
	if err != nil {
		logger.Error("configuration", "error", err)
		os.Exit(1)
	}
	logger = slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.SlogLevel()}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := internal.OpenDB(ctx, cfg.DBURL)
	if err != nil {
		logger.Error("database", "error", err)
		os.Exit(1)
	}
	defer pool.Close()
	if err := internal.Migrate(ctx, pool); err != nil {
		logger.Error("migrations", "error", err)
		os.Exit(1)
	}
	cache, err := internal.NewCache(cfg.RedisURL)
	if err != nil {
		logger.Warn("redis", "error", err)
	}
	defer cache.Close()
	store := internal.NewStore(pool)
	app := internal.NewServer(cfg, store, cache, logger)
	defer app.Close()
	httpServer := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           app.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		logger.Info("waystation server listening", "addr", cfg.Addr(), "env", cfg.Env)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server", "error", err)
			stop()
		}
	}()
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Warn("shutdown", "error", err)
	}
}
