package internal

import (
	"strings"
	"testing"
	"time"
)

func TestLoadConfigRefreshDefaults(t *testing.T) {
	clearAssetConfigEnv(t)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RefreshGrace != 30*time.Second {
		t.Fatalf("RefreshGrace = %s", cfg.RefreshGrace)
	}
	if cfg.RefreshCleanupRetention != 30*24*time.Hour {
		t.Fatalf("RefreshCleanupRetention = %s", cfg.RefreshCleanupRetention)
	}
}

func TestLoadConfigRefreshOverrides(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_REFRESH_GRACE", "5s")
	t.Setenv("WAYSTATION_REFRESH_RETENTION", "48h")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RefreshGrace != 5*time.Second || cfg.RefreshCleanupRetention != 48*time.Hour {
		t.Fatalf("refresh config = %s/%s", cfg.RefreshGrace, cfg.RefreshCleanupRetention)
	}
}

func TestLoadConfigRejectsInvalidRefreshWindows(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_REFRESH_GRACE", "soon")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "WAYSTATION_REFRESH_GRACE") {
		t.Fatalf("LoadConfig grace error = %v", err)
	}
}

func TestLoadConfigRejectsNegativeRefreshRetention(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_REFRESH_RETENTION", "-1s")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "WAYSTATION_REFRESH_RETENTION") {
		t.Fatalf("LoadConfig retention error = %v", err)
	}
}
