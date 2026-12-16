package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyConfigMigrationPreservesCredentialsAndNormalizes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	// Simulate an older version config.json missing newer routing fields & containing legacy cooldown keys
	legacy := `{
  "listen": "127.0.0.1:8686",
  "panel_auth": {
    "password_hash": "sha256$deadbeef$cafebabe"
  },
  "api_keys": [
    {"id": "k1", "name": "LegacyClient", "key": "qw-legacy-secret", "enabled": true, "created_at": "2026-01-01 00:00:00"}
  ],
  "retry": {
    "max_retries": 4,
    "short_cooldown_sec": 60,
    "long_cooldown_sec": 1800
  }
}`
	if err := os.WriteFile(cfgPath, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	mgr, created, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate legacy config: %v", err)
	}
	if created {
		t.Fatalf("expected created=false for existing legacy config")
	}
	cfg := mgr.Get()
	if cfg.PanelAuth.PasswordHash != "sha256$deadbeef$cafebabe" {
		t.Fatalf("panel password hash lost during migration: %+v", cfg.PanelAuth)
	}
	if len(cfg.APIKeys) != 1 || cfg.APIKeys[0].Key != "qw-legacy-secret" {
		t.Fatalf("api_keys lost during migration: %+v", cfg.APIKeys)
	}
	if cfg.Retry.MaxRetries != 4 || cfg.Retry.RenewLeadSec <= 0 || cfg.Routing.PrefixMode != "both" {
		t.Fatalf("normalized fields unexpected: %+v", cfg)
	}
	if cfg.Routing.ModelEfforts == nil || cfg.Routing.ModelVision == nil || cfg.Routing.Aliases == nil {
		t.Fatalf("expected new routing maps initialized after migration")
	}

	// Verify normalized config was atomically written back with preserved credentials
	rewritten, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read migrated config: %v", err)
	}
	text := string(rewritten)
	if !strings.Contains(text, `"sha256$deadbeef$cafebabe"`) || !strings.Contains(text, `"qw-legacy-secret"`) || !strings.Contains(text, `"prefix_mode": "both"`) {
		t.Fatalf("migrated config missing expected fields:\n%s", text)
	}
}
