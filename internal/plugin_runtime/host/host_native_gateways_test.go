package host

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	platformio "MaiGo/internal/platform_io"
	"MaiGo/internal/platform_io/drivers/qq_official"
	"MaiGo/internal/platform_io/drivers/snowluma"
	"MaiGo/internal/plugin_runtime/protocol"
)

func TestEnsureNativeMessageGatewaysSeedsQQAndSnowluma(t *testing.T) {
	h := NewHost()
	h.EnsureNativeMessageGateways()
	if entry := h.components.MessageGateway(snowluma.PluginID, snowluma.GatewayName, false, ""); entry == nil {
		t.Fatal("snowluma gateway missing")
	}
	if entry := h.components.MessageGateway(qq_official.PluginID, qq_official.GatewayName, false, ""); entry == nil {
		t.Fatal("qq official gateway missing")
	}
}

func TestApplyNativeMessageGatewayStateDoesNotRequirePluginDriver(t *testing.T) {
	h := NewHost()
	h.EnsureNativeMessageGateways()
	state, info, err := h.applyNativeMessageGatewayState(context.Background(), snowluma.PluginID, protocol.MessageGatewayStateUpdatePayload{
		GatewayName: snowluma.GatewayName,
		Ready:       true,
		Platform:    snowluma.PlatformQQ,
		AccountID:   "123456",
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !state.Ready || state.AccountID != "123456" {
		t.Fatalf("state=%+v", state)
	}
	if info["account_id"] != "123456" {
		t.Fatalf("info=%v", info)
	}
	stored, ok := h.MessageGatewayState(snowluma.PluginID, snowluma.GatewayName)
	if !ok || !stored.Ready || stored.AccountID != "123456" {
		t.Fatalf("stored=%+v ok=%v", stored, ok)
	}
}

func TestNativeSnowlumaStrictConfigBlocksApplyAndStart(t *testing.T) {
	dir := t.TempDir()
	prev, hadPrev := platformio.DefaultNativeRuntime().Get(snowluma.PluginID)
	t.Cleanup(func() {
		if hadPrev {
			_ = platformio.DefaultNativeRuntime().Register(prev)
		} else {
			platformio.DefaultNativeRuntime().Unregister(snowluma.PluginID)
		}
	})
	if err := platformio.DefaultNativeRuntime().Register(platformio.NativeRegistration{
		PluginID:      snowluma.PluginID,
		DirectoryName: snowluma.DirectoryName,
		ConfigRoot:    dir,
		GatewayNames:  []string{snowluma.GatewayName},
		DefaultConfig: snowluma.DefaultConfigMap(),
		ConfigSchema:  snowluma.ConfigSchemaMap(),
		Factory:       snowluma.NewFactoryStandalone(),
	}); err != nil {
		t.Fatal(err)
	}

	h := NewHost()
	if _, err := h.ValidatePluginConfig(context.Background(), snowluma.PluginID, map[string]any{
		"plugin": map[string]any{"enabled": "enabled"},
	}); err == nil {
		t.Fatal("ValidatePluginConfig should reject invalid bool")
	}

	configPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(configPath, []byte("[plugin]\nenabled = true\nqq_face_parse_mode = \"invalid\"\nconfig_version = \"2.8.0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := h.InspectPluginConfig(context.Background(), snowluma.PluginID, nil, false)
	if err != nil {
		t.Fatalf("InspectPluginConfig err = %v", err)
	}
	if snapshot.Success || snapshot.ConfigError == "" {
		t.Fatalf("expected ConfigError in snapshot, got %+v", snapshot)
	}
	status, err := h.ApplyPluginConfig(context.Background(), snowluma.PluginID)
	if err != nil || status != "config_error" {
		t.Fatalf("ApplyPluginConfig = (%q, %v), want (config_error, nil)", status, err)
	}
	if err := h.StartNativeRuntimeIfEnabled(context.Background(), snowluma.PluginID); err == nil {
		t.Fatal("StartNativeRuntimeIfEnabled must reject invalid config instead of falling back to defaults")
	}
}
