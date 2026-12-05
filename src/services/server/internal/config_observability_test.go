package internal

import (
	"strings"
	"testing"
)

func TestLoadConfigObservabilityDefaults(t *testing.T) {
	clearAssetConfigEnv(t)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RateLimitDisabled {
		t.Fatal("rate limiting must be enabled by default")
	}
	if cfg.TrustProxy {
		t.Fatal("X-Forwarded-For must not be trusted by default")
	}
	if cfg.MetricsToken != "" {
		t.Fatalf("MetricsToken = %q", cfg.MetricsToken)
	}
}

func TestLoadConfigObservabilityOverrides(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_METRICS_TOKEN", "metrics-secret")
	t.Setenv("WAYSTATION_TRUST_PROXY", "true")
	t.Setenv("WAYSTATION_RATE_LIMIT_ENABLED", "false")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MetricsToken != "metrics-secret" || !cfg.TrustProxy || !cfg.RateLimitDisabled {
		t.Fatalf("observability config = %+v", cfg)
	}
}

func TestLoadConfigRejectsInvalidObservabilityBooleans(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_TRUST_PROXY", "sometimes")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "WAYSTATION_TRUST_PROXY") {
		t.Fatalf("LoadConfig error = %v", err)
	}
}
