package plugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	platformio "MaiGo/internal/platform_io"
	"MaiGo/internal/platform_io/drivers/snowluma"
	"MaiGo/internal/plugin_market"
	pluginruntime "MaiGo/internal/plugin_runtime"
)

func TestWriteInstallFailureCarriesStructuredConflict(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeInstallFailure(recorder, &pluginmarket.MarketError{
		StatusCode: http.StatusConflict,
		Message:    "存在本地代码修改，可备份后强制更新",
		Payload: &pluginmarket.CodeConflict{
			Code:         "local_changes",
			Message:      "存在本地代码修改，可备份后强制更新",
			Files:        []string{"plugin.py"},
			TargetCommit: strings.Repeat("d", 40),
		},
	})
	if recorder.Code != http.StatusConflict {
		t.Fatalf("状态码应为 409，实际: %d", recorder.Code)
	}
	var body struct {
		Detail pluginmarket.CodeConflict `json:"detail"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Detail.Code != "local_changes" || len(body.Detail.Files) != 1 || body.Detail.TargetCommit == "" {
		t.Fatalf("409 响应应携带结构化冲突详情: %s", recorder.Body.String())
	}
}

func TestMarketplaceUpdateRejectsInvalidExpectedCommit(t *testing.T) {
	deps := Deps{PluginMarket: pluginmarket.NewService()}
	request := httptest.NewRequest(http.MethodPost, "/plugins/update",
		strings.NewReader(`{"plugin_id":"demo.plugin","force":true,"expected_commit":"not-a-commit"}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	deps.handlePluginMarketplaceUpdate(recorder, request)
	if recorder.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 expected_commit 应返回 422，实际: %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestHandlePluginConfigUpdateRejectsInvalidSnowlumaConfig(t *testing.T) {
	instanceDir := t.TempDir()
	pluginDir := filepath.Join(instanceDir, "plugins", snowluma.DirectoryName)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "_manifest.json"), []byte(`{"id":"`+snowluma.PluginID+`","name":"snowluma","version":"1.3.3"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	initialTOML := "[plugin]\nenabled = false\nconfig_version = \"2.8.0\"\n"
	configPath := filepath.Join(pluginDir, "config.toml")
	if err := os.WriteFile(configPath, []byte(initialTOML), 0o600); err != nil {
		t.Fatal(err)
	}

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
		ConfigRoot:    pluginDir,
		GatewayNames:  []string{snowluma.GatewayName},
		DefaultConfig: snowluma.DefaultConfigMap(),
		ConfigSchema:  snowluma.ConfigSchemaMap(),
		Factory:       snowluma.NewFactoryStandalone(),
	}); err != nil {
		t.Fatal(err)
	}

	host := pluginruntime.NewHost()
	deps := Deps{PluginHost: host, InstanceDir: instanceDir}
	router := chi.NewRouter()
	router.Put("/config/{plugin_id}", deps.handlePluginConfigUpdate)

	for _, body := range []string{
		`{"config":{"client":{"port":0}}}`,
		`{"config":{"plugin":{"enabled":"enabled"}}}`,
		`{"config":{"filters":{"ban_user_id":["not-a-qq"]}}}`,
	} {
		req := httptest.NewRequest(http.MethodPut, "/config/"+snowluma.PluginID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d %s", body, rec.Code, rec.Body.String())
		}
		raw, err := os.ReadFile(configPath)
		if err != nil || string(raw) != initialTOML {
			t.Fatalf("invalid config modified file on disk: %q, err=%v", string(raw), err)
		}
	}

	// 合法更新应成功落盘并同步
	validReq := httptest.NewRequest(http.MethodPut, "/config/"+snowluma.PluginID, strings.NewReader(`{"config":{"client":{"port":3002}}}`))
	validReq.Header.Set("Content-Type", "application/json")
	validRec := httptest.NewRecorder()
	router.ServeHTTP(validRec, validReq)
	if validRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid update, got %d %s", validRec.Code, validRec.Body.String())
	}
	snapshot, err := host.InspectPluginConfig(context.Background(), snowluma.PluginID, nil, false)
	if err != nil || snapshot.ConfigError != "" {
		t.Fatalf("InspectPluginConfig after valid save: %+v, err=%v", snapshot, err)
	}
}
