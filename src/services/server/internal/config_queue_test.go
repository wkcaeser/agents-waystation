package internal

import "testing"

func TestLoadConfigHostQueueDefaultsOn(t *testing.T) {
	clearAssetConfigEnv(t)
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HostQueue {
		t.Fatal("HostQueue should default to true (durable harness-agnostic queue)")
	}
}

func TestLoadConfigHostQueueCanBeDisabled(t *testing.T) {
	clearAssetConfigEnv(t)
	t.Setenv("WAYSTATION_HOST_QUEUE", "0")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HostQueue {
		t.Fatal("WAYSTATION_HOST_QUEUE=0 should disable the durable queue")
	}
}
