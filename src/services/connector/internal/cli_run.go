package internal

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
)

// loadConfigForRun mirrors LoadConfig but sends flag diagnostics to the CLI's
// stderr so tests and embedders can capture them.
func loadConfigForRun(args []string, output io.Writer) (Config, error) {
	fs, values := newConfigFlagSet("waystation-connector", output)
	if err := fs.Parse(args); err != nil {
		return values.cfg, err
	}
	return values.finalize()
}

// defaultRunConnector is the historical long-running path. Exit codes are kept
// at 1 for errors so existing scripts that call the connector without a
// subcommand see no regression; the finite commands use the documented codes.
func (c *CLI) defaultRunConnector(ctx context.Context, args []string) int {
	level := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WAYSTATION_LOG_LEVEL"))) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	logger := slog.New(slog.NewTextHandler(c.out(), &slog.HandlerOptions{Level: level}))
	cfg, err := loadConfigForRun(args, c.err())
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		logger.Error("configuration", "error", err)
		return exitInternal
	}
	state, err := LoadOrCreateState(cfg)
	if err != nil {
		logger.Error("state", "error", err)
		return exitInternal
	}
	if cfg.PairCode != "" {
		state, err = Pair(ctx, cfg, state)
		if err != nil {
			logger.Error("pair", "error", err)
			return exitInternal
		}
		if err := SaveState(cfg, state); err != nil {
			logger.Error("save state", "error", err)
			return exitInternal
		}
	}
	if state.Token == "" {
		logger.Error("connector is not paired; provide --pair-code or --token")
		return exitInternal
	}
	lock := flock.New(filepath.Join(cfg.StateDir, "connector.lock"))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		logger.Error("another connector instance is already running for this state directory")
		return exitInternal
	}
	defer lock.Unlock()
	index, err := OpenIndex(cfg.StateDir)
	if err != nil {
		logger.Error("index", "error", err)
		return exitInternal
	}
	defer index.Close()
	runtime := NewRuntime(cfg, state, index, logger)
	defer runtime.Close()
	if err := runtime.Run(ctx); err != nil && err != context.Canceled {
		logger.Error("connector stopped", "error", err)
		return exitInternal
	}
	return exitOK
}
