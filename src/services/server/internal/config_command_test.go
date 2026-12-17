package internal

import (
	"strings"
	"testing"
	"time"
)

func TestLoadConfigCommandRetentionDefault(t *testing.T) {
	clearAssetConfigEnv(t)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CommandRetention != 30*24*time.Hour {
		t.Fatalf("CommandRetention = %s", cfg.CommandRetention)
	}
}

func TestLoadConfigCommandRetentionOverride(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_COMMAND_RETENTION", "168h")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CommandRetention != 7*24*time.Hour {
		t.Fatalf("CommandRetention = %s", cfg.CommandRetention)
	}
}

func TestLoadConfigCommandRetentionZeroAndInvalid(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_COMMAND_RETENTION", "0")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CommandRetention != 0 {
		t.Fatalf("CommandRetention = %s", cfg.CommandRetention)
	}

	t.Setenv("WAYSTATION_COMMAND_RETENTION", "30 days")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "WAYSTATION_COMMAND_RETENTION") {
		t.Fatalf("LoadConfig invalid retention error = %v", err)
	}
}
