package internal

import (
	"strings"
	"testing"
	"time"
)

func clearAssetConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"WAYSTATION_ENV", "WAYSTATION_PUBLIC_URL", "WAYSTATION_DB_URL", "WAYSTATION_SECRET",
		"WAYSTATION_SMTP_URL", "WAYSTATION_EMAIL_FROM", "WAYSTATION_GOOGLE_CLIENT_ID",
		"WAYSTATION_GOOGLE_CLIENT_SECRET", "WAYSTATION_GOOGLE_REDIRECT_URL",
		"WAYSTATION_S3_ENDPOINT", "WAYSTATION_S3_BUCKET", "WAYSTATION_S3_ACCESS_KEY", "WAYSTATION_S3_SECRET_KEY",
		"WAYSTATION_ASSET_DIR", "WAYSTATION_ASSET_IMAGE_MAX_BYTES", "WAYSTATION_ASSET_MAX_BYTES",
		"WAYSTATION_ASSET_URL_TTL", "WAYSTATION_ASSET_ALLOWED_MIME", "WAYSTATION_ALLOWED_ORIGINS",
		"WAYSTATION_METRICS_TOKEN", "WAYSTATION_TRUST_PROXY", "WAYSTATION_RATE_LIMIT_ENABLED",
		"WAYSTATION_REFRESH_GRACE", "WAYSTATION_REFRESH_RETENTION", "WAYSTATION_COMMAND_RETENTION",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("WAYSTATION_DB_URL", "postgresql://waystation@127.0.0.1:55432/waystation?sslmode=disable")
	t.Setenv("WAYSTATION_SECRET", strings.Repeat("s", 32))
}

func TestLoadConfigAssetDefaults(t *testing.T) {
	clearAssetConfigEnv(t)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AssetDir != defaultAssetDir {
		t.Fatalf("AssetDir = %q", cfg.AssetDir)
	}
	if cfg.AssetImageMaxBytes != defaultAssetImageMaxBytes || cfg.AssetMaxBytes != defaultAssetMaxBytes {
		t.Fatalf("asset limits = %d/%d", cfg.AssetImageMaxBytes, cfg.AssetMaxBytes)
	}
	if cfg.AssetURLTTL != defaultAssetURLTTL {
		t.Fatalf("AssetURLTTL = %s", cfg.AssetURLTTL)
	}
	if len(cfg.AssetAllowedMIME) == 0 {
		t.Fatal("AssetAllowedMIME is empty")
	}
	for _, wanted := range []string{"image/png", "application/pdf", "text/plain"} {
		found := false
		for _, entry := range cfg.AssetAllowedMIME {
			if entry == wanted {
				found = true
			}
		}
		if !found {
			t.Fatalf("default MIME allowlist is missing %q: %v", wanted, cfg.AssetAllowedMIME)
		}
	}
}

func TestLoadConfigAssetOverrides(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_ASSET_DIR", "/var/lib/waystation/assets")
	t.Setenv("WAYSTATION_ASSET_IMAGE_MAX_BYTES", "1048576")
	t.Setenv("WAYSTATION_ASSET_MAX_BYTES", "2097152")
	t.Setenv("WAYSTATION_ASSET_URL_TTL", "2m")
	t.Setenv("WAYSTATION_ASSET_ALLOWED_MIME", "image/png, text/plain")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AssetDir != "/var/lib/waystation/assets" || cfg.AssetImageMaxBytes != 1<<20 || cfg.AssetMaxBytes != 2<<20 {
		t.Fatalf("asset config = %+v", cfg)
	}
	if cfg.AssetURLTTL != 2*time.Minute {
		t.Fatalf("AssetURLTTL = %s", cfg.AssetURLTTL)
	}
	if len(cfg.AssetAllowedMIME) != 2 || cfg.AssetAllowedMIME[0] != "image/png" || cfg.AssetAllowedMIME[1] != "text/plain" {
		t.Fatalf("AssetAllowedMIME = %v", cfg.AssetAllowedMIME)
	}
}

func TestLoadConfigRejectsS3Configuration(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_S3_ENDPOINT", "https://minio.example.test")
	_, err := LoadConfig()
	if err == nil || !strings.Contains(err.Error(), "S3 asset storage is not implemented") {
		t.Fatalf("LoadConfig error = %v, want explicit S3 rejection", err)
	}
}

func TestLoadConfigRejectsInvalidAssetLimits(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_ASSET_IMAGE_MAX_BYTES", "4096")
	t.Setenv("WAYSTATION_ASSET_MAX_BYTES", "1024")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "must not exceed") {
		t.Fatalf("LoadConfig error = %v", err)
	}
}
