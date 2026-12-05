package internal

import (
	"strings"
	"testing"
)

func TestLoadConfigGoogleIssuerDefault(t *testing.T) {
	clearAssetConfigEnv(t)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GoogleIssuer != "https://accounts.google.com" {
		t.Fatalf("GoogleIssuer = %q", cfg.GoogleIssuer)
	}
}

func TestLoadConfigGoogleIssuerOverride(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_GOOGLE_ISSUER", "http://127.0.0.1:9999")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GoogleIssuer != "http://127.0.0.1:9999" {
		t.Fatalf("GoogleIssuer = %q", cfg.GoogleIssuer)
	}
}

func TestLoadConfigRejectsInvalidGoogleIssuer(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_GOOGLE_ISSUER", "not a url")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "WAYSTATION_GOOGLE_ISSUER") {
		t.Fatalf("LoadConfig error = %v", err)
	}
}
