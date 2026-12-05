package internal

import (
	"log/slog"
	"testing"
)

func TestConfigSlogLevel(t *testing.T) {
	clearAssetConfigEnv(t)
	tests := []struct {
		raw  string
		want slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"warning", slog.LevelWarn},
		{"error", slog.LevelError},
		{"DEBUG", slog.LevelDebug},
		{"", slog.LevelInfo},
		{"bogus", slog.LevelInfo},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			t.Setenv("WAYSTATION_LOG_LEVEL", tt.raw)
			cfg, err := LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.SlogLevel(); got != tt.want {
				t.Fatalf("SlogLevel() = %v, want %v", got, tt.want)
			}
		})
	}
}
