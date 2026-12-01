package test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pluginmarket "MaiGo/internal/plugin_market"
	pluginruntime "MaiGo/internal/plugin_runtime"
	"MaiGo/internal/plugin_runtime/artifact"
	auth "MaiGo/internal/webui/middleware"
	webuiplugin "MaiGo/internal/webui/routers/plugin"
)

const goPluginID = "test.native-go"

func TestNativeGoPluginWebUILifecycle(t *testing.T) {
	t.Setenv("MAIBOT_PLUGIN_DIRS", "")
	dir := t.TempDir()
	source := t.TempDir()
	build := nativePluginBuilder(t, source)
	build("1.0.0")
	git := func(root string, args ...string) {
		t.Helper()
		runNativePluginCommand(t, root, "git", append([]string{"-c", "user.name=Plugin Test", "-c", "user.email=plugin@example.invalid"}, args...)...)
	}
	git(source, "init", "-b", "main")
	commit := func() {
		git(source, "add", "--", "_manifest.json", "resource.txt", "bin")
		git(source, "commit", "-m", "Package native plugin")
	}
	commit()

	host := pluginruntime.NewHost()
	host.SetInstanceRoot(dir)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := host.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := host.RegisterCapability("fixture.echo", func(_ context.Context, id, _ string, args map[string]any) (any, error) {
		return fmt.Sprintf("%s=%v", id, args["value"]), nil
	}); err != nil {
		t.Fatal(err)
	}
	service := pluginmarket.NewService()
	service.SetInstanceDir(dir)
	service.SetRuntime(pluginmarket.NewRuntimeCoordinator(host))
	deps := newTestDeps(dir)
	deps.PluginHost, deps.PluginMarket = host, service
	router := setupTestRouter(deps)
	request := func(method, path, body string, status int, contains string) {
		t.Helper()
		response := serve(router, authenticatedRequest(method, "/api/webui/plugins"+path, body))
		if response.Code != status || !strings.Contains(response.Body.String(), contains) {
			t.Fatalf("%s %s: status=%d body=%s", method, path, response.Code, response.Body.String())
		}
	}

	zipRequest := nativePluginZipRequest(t, source)
	if response := serve(router, zipRequest.Clone(t.Context())); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated ZIP install: %d %s", response.Code, response.Body.String())
	}
	zipRequest.AddCookie(&http.Cookie{Name: auth.WebUISessionCookieName, Value: testSessionToken})
	if response := serve(router, zipRequest); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), goPluginID) {
		t.Fatalf("ZIP install: %d %s", response.Code, response.Body.String())
	}
	duplicate := nativePluginZipRequest(t, source)
	duplicate.AddCookie(&http.Cookie{Name: auth.WebUISessionCookieName, Value: testSessionToken})
	if response := serve(router, duplicate); response.Code != http.StatusConflict {
		t.Fatalf("duplicate ZIP install: %d %s", response.Code, response.Body.String())
	}
	pluginDir, err := pluginmarket.FindInstalledPlugin(filepath.Join(dir, "plugins"), goPluginID)
	if err != nil || pluginDir == "" {
		t.Fatalf("installed plugin directory: %q %v", pluginDir, err)
	}
	if host.HasEnabledPythonBridgePlugins() {
		t.Fatal("Go plugin requires Python")
	}
	request(http.MethodGet, "/installed", "", http.StatusOK, goPluginID)
	host.StartGoPlugins(t.Context())
	request(http.MethodGet, "/runtime/plugins/"+goPluginID+"/components", "", http.StatusOK, "fixture-command")

	call := func(method string, expected any) {
		t.Helper()
		reply, err := host.InvokeAPI(t.Context(), goPluginID, method, nil, 3000)
		if err != nil || reply.Error != nil || reply.Payload["result"] != expected {
			t.Fatalf("invoke %s: payload=%v error=%v transport=%v", method, reply.Payload, reply.Error, err)
		}
	}
	call("inspect", "1.0.0:hello:test.native-go=hello")
	if result, err := host.InvokeAPI(t.Context(), goPluginID, "forbidden", nil, 3000); err != nil || !strings.Contains(fmt.Sprint(result.Error), "fixture.denied") {
		t.Fatalf("forbidden capability: %v %v", result, err)
	}
	configPath := "/config/" + goPluginID
	request(http.MethodPut, configPath, `{"config":{"sample":{"message":"updated"}}}`, http.StatusOK, "updated")
	call("inspect", "1.0.0:updated:test.native-go=updated")
	request(http.MethodPost, configPath+"/toggle", "{}", http.StatusOK, "inactive")
	if len(host.ListPlugins()) != 0 {
		t.Fatal("disabled plugin retained its registration")
	}
	request(http.MethodGet, configPath+"/widgets", "", http.StatusOK, "updated")
	request(http.MethodPost, configPath+"/toggle", "{}", http.StatusOK, "success")
	call("inspect", "1.0.0:updated:test.native-go=updated")

	git(pluginDir, "init", "-b", "main")
	git(pluginDir, "remote", "add", "origin", source)
	git(pluginDir, "config", "url."+filepath.ToSlash(source)+".insteadOf", "https://example.invalid/native-go")
	git(pluginDir, "fetch", "origin", "main")
	git(pluginDir, "reset", "--mixed", "origin/main")
	build("1.1.0")
	commit()
	updateBody := `{"plugin_id":"` + goPluginID + `"}`
	request(http.MethodPost, "/update", updateBody, http.StatusOK, "1.1.0")
	call("inspect", "1.1.0:updated:test.native-go=updated")
	if progress := webuiplugin.DefaultProgressHub().Snapshot(); progress.Stage != "success" || progress.PluginID == nil || *progress.PluginID != goPluginID {
		t.Fatalf("update progress: %v", progress)
	}

	build("1.2.0")
	commit()
	request(http.MethodPost, "/update", updateBody, http.StatusConflict, "activation refused")
	if progress := webuiplugin.DefaultProgressHub().Snapshot(); progress.Stage != "error" || progress.Error == nil || !strings.Contains(*progress.Error, "activation refused") {
		t.Fatalf("failed update progress: %v", progress)
	}
	call("inspect", "1.1.0:updated:test.native-go=updated")
	if snapshot := host.LoadedPluginVersions(); snapshot[goPluginID] != "1.1.0" {
		t.Fatalf("loaded versions: %v", snapshot)
	}
	manifest, err := artifact.ReadManifest(pluginDir)
	if err != nil || manifest.Version != "1.1.0" {
		t.Fatalf("rolled back manifest: %v %v", manifest, err)
	}
	if _, err := host.ReloadPlugins(t.Context(), []string{goPluginID}, "manual", nil); err != nil {
		t.Fatal(err)
	}
	call("inspect", "1.1.0:updated:test.native-go=updated")
	build("1.3.0")
	newPackage := nativePluginZipRequest(t, source)
	newPackage.AddCookie(&http.Cookie{Name: auth.WebUISessionCookieName, Value: testSessionToken})
	if response := serve(router, newPackage); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "backup_path") {
		t.Fatalf("ZIP upgrade: %d %s", response.Code, response.Body.String())
	}
	call("inspect", "1.3.0:updated:test.native-go=updated")
	request(http.MethodPost, "/uninstall", updateBody, http.StatusOK, goPluginID)
	if len(host.ListPlugins()) != 0 {
		t.Fatal("uninstalled plugin retained its registration")
	}
	if _, err := os.Stat(pluginDir); !os.IsNotExist(err) {
		t.Fatalf("plugin directory after uninstall: %v", err)
	}
}

func nativePluginBuilder(t *testing.T, source string) func(string) {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module native.fixture\n\ngo 1.26.5\n\nrequire MaiGo v0.0.0\nreplace MaiGo => %q\n", filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(source, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "main.go"), []byte(nativePluginFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	executable := artifact.NativeEntrypoint(source)
	if err := os.MkdirAll(filepath.Dir(executable), 0o755); err != nil {
		t.Fatal(err)
	}
	return func(version string) {
		t.Helper()
		runNativePluginCommand(t, source, "go", "build", "-ldflags", "-X main.version="+version, "-o", executable, ".")
		manifest := fmt.Sprintf(`{
  "manifest_version": 2,
  "id": "%s",
  "version": "%s",
  "name": "Native fixture",
  "description": "Go plugin lifecycle fixture",
  "author": {"name":"Test", "url":"https://example.invalid"},
  "license": "MIT",
  "urls": {"repository":"https://example.invalid/native-go"},
  "host_application": {"min_version":"1.0.0","max_version":"999.999.999"},
  "sdk": {"min_version":"2.23.0","max_version":"2.99.99"},
  "dependencies": [],
  "capabilities": ["fixture.echo"],
  "i18n": {"default_locale":"zh-CN","supported_locales":["zh-CN"]}
}`, goPluginID, version)
		if !json.Valid([]byte(manifest)) {
			t.Fatal("invalid fixture manifest")
		}
		if err := os.WriteFile(filepath.Join(source, "_manifest.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(source, "resource.txt"), []byte(version), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func runNativePluginCommand(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = dir
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, output)
	}
}

func nativePluginZipRequest(t *testing.T, source string) *http.Request {
	t.Helper()
	return pluginZipRequest(t, source, []string{
		filepath.Join(source, "_manifest.json"),
		filepath.Join(source, "resource.txt"),
		artifact.NativeEntrypoint(source),
	})
}

func pluginZipRequest(t *testing.T, source string, files []string) *http.Request {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name, err := filepath.Rel(source, path)
		if err != nil {
			t.Fatal(err)
		}
		entry, err := writer.Create(filepath.ToSlash(name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "native.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.WriteTo(part); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/webui/plugins/install-zip", &body)
	request.Header.Set("Content-Type", form.FormDataContentType())
	return request
}

const nativePluginFixture = `package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"MaiGo/plugins/sdk"
)

var version = "dev"

func message(ctx *sdk.Context) string {
	return ctx.Config["sample"].(map[string]any)["message"].(string)
}

func main() {
	err := sdk.Serve(sdk.Plugin{
		Metadata: sdk.Metadata{
			ID: "test.native-go", Version: version,
			DefaultConfig: map[string]any{"sample": map[string]any{"message":"hello"}},
			Components: []sdk.Component{
				{Type: "API", Name: "inspect", Invoke: func(ctx *sdk.Context, _ map[string]any) (any, error) {
					value, err := ctx.Call("fixture.echo", map[string]any{"value": message(ctx)})
					return fmt.Sprintf("%s:%s:%v", version, message(ctx), value), err
				}},
				{Type: "API", Name: "forbidden", Invoke: func(ctx *sdk.Context, _ map[string]any) (any, error) {
					return ctx.Call("fixture.denied", nil)
				}},
				{Type: "COMMAND", Name: "fixture-command", Metadata: map[string]any{"pattern":"^/fixture$"},
					Invoke: func(ctx *sdk.Context, _ map[string]any) (any, error) { return message(ctx), nil }},
			},
		},
		OnLoad: func(ctx *sdk.Context) error {
			if version == "1.2.0" {
				return errors.New("activation refused")
			}
			resource, err := os.ReadFile(filepath.Join(ctx.SourceDir, "resource.txt"))
			if err != nil || string(resource) != version {
				return fmt.Errorf("resource version mismatch: %s %v", resource, err)
			}
			path := filepath.Join(ctx.DataDir, "state")
			if version == "1.0.0" {
				return os.WriteFile(path, []byte("durable"), 0600)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "durable" {
				return fmt.Errorf("plugin data missing: %s %v", data, err)
			}
			return nil
		},
		ConfigWidgets: func(ctx *sdk.Context, _ string) (map[string]any, error) {
			return map[string]any{"widgets":[]any{}, "values":map[string]any{"message":message(ctx)}}, nil
		},
	})
	if err != nil {
		panic(err)
	}
}
`
