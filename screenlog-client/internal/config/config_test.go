package config

import (
	"path/filepath"
	"testing"
)

func TestLoadSaveAndValidate(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	// Missing file returns defaults.
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load missing file failed: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}
	if cfg.RetentionDays != 30 {
		t.Fatalf("expected 30 retention days, got %d", cfg.RetentionDays)
	}

	// Round-trip save/load.
	cfg.DataDir = dir
	cfg.CaptureFPS = 0.5
	cfg.ExcludedApps = append(cfg.ExcludedApps, "MyVault")
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	got, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load saved config failed: %v", err)
	}
	if got.CaptureFPS != 0.5 || got.DataDir != dir {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	// Non-loopback MCP address must be rejected.
	bad := DefaultConfig()
	bad.MCPHTTPAddr = "0.0.0.0:47890"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected Validate to reject non-loopback address")
	}
}
