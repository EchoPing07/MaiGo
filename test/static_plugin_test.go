package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	pluginmarket "MaiGo/internal/plugin_market"
	pluginruntime "MaiGo/internal/plugin_runtime"
	"MaiGo/internal/plugin_runtime/artifact"
	auth "MaiGo/internal/webui/middleware"
	webuiplugin "MaiGo/internal/webui/routers/plugin"
)

const staticPluginID = "test.static-python"

func TestStaticPythonPluginWebUILifecycle(t *testing.T) {
	t.Setenv("MAIBOT_PLUGIN_DIRS", "")
	instance, source := t.TempDir(), t.TempDir()
	host := pluginruntime.NewHost()
	host.SetInstanceRoot(instance)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := host.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	if err := host.RegisterCapability("fixture.echo", func(_ context.Context, id, name string, args map[string]any) (any, error) {
		return fmt.Sprintf("%s:%s", id, args["value"]), nil
	}); err != nil {
		t.Fatal(err)
	}
	service := pluginmarket.NewService()
	service.SetInstanceDir(instance)
	service.SetRuntime(pluginmarket.NewRuntimeCoordinator(host))
	deps := newTestDeps(instance)
	deps.PluginHost, deps.PluginMarket = host, service
	router := setupTestRouter(deps)
	request := func(method, path, body string, status int) string {
		t.Helper()
		resp := serve(router, authenticatedRequest(method, "/api/webui/plugins"+path, body))
		if resp.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, resp.Code, resp.Body.String())
		}
		return resp.Body.String()
	}
	write := func(file, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	version := func(text string) {
		write("_manifest.json", strings.ReplaceAll(staticPluginManifest, "<version>", text))
	}
	upload := func(want int, fragment string) {
		t.Helper()
		paths := []string{}
		for _, name := range []string{"plugin.py", "settings.py", "_manifest.json"} {
			paths = append(paths, filepath.Join(source, name))
		}
		req := pluginZipRequest(t, source, paths)
		req.AddCookie(&http.Cookie{Name: auth.WebUISessionCookieName, Value: testSessionToken})
		resp := serve(router, req)
		if resp.Code != want || !strings.Contains(resp.Body.String(), fragment) {
			t.Fatalf("ZIP: %d %s", resp.Code, resp.Body.String())
		}
	}
	version("1.0.0")
	write("settings.py", staticSettings)
	write("plugin.py", "import importlib\n"+staticPluginSource)
	upload(http.StatusBadRequest, "plugin.py:1:")
	pluginDir, err := pluginmarket.FindInstalledPlugin(filepath.Join(instance, "plugins"), staticPluginID)
	if err != nil || pluginDir != "" {
		t.Fatalf("unsupported ZIP published: %q %v", pluginDir, err)
	}
	write("plugin.py", staticPluginSource)
	upload(http.StatusOK, staticPluginID)
	host.StartGoPlugins(t.Context())
	if len(host.ListPlugins()) != 0 {
		t.Fatal("default-disabled plugin was activated")
	}
	configPath := "/config/" + staticPluginID
	request(http.MethodPost, configPath+"/toggle", "{}", http.StatusOK)
	records := host.ListPlugins()
	if len(records) != 1 || records[0].GoArtifactMode != string(artifact.ModeStatic) || records[0].GoArtifactDigest == "" || host.HasActiveRunner() {
		t.Fatalf("unexpected loaded plugin: %v / Python connected=%t", records, host.HasActiveRunner())
	}
	if usage := request(http.MethodGet, "/usage", "", http.StatusOK); !strings.Contains(usage, staticPluginID) {
		t.Fatalf("usage does not include the static plugin: %s", usage)
	}
	api := func(name string, args map[string]any) map[string]any {
		t.Helper()
		result, err := host.InvokeAPI(t.Context(), staticPluginID, name, args, 5000)
		if err != nil || result.Error != nil {
			t.Fatalf("invoke %s: %+v %v", name, result, err)
		}
		return result.Payload
	}
	assertResult := func(payload map[string]any, want any) {
		t.Helper()
		if payload["success"] != true || payload["result"] != want {
			t.Fatalf("payload %v, expected %v", payload, want)
		}
	}
	first := api("describe", map[string]any{"count": int64(3)})
	assertResult(first, "fixture/hello/6/test.static-python:hello")
	allowed, _ := host.DispatchEvent(t.Context(), "on_message", map[string]any{"message_id": "fixture"}, nil)
	if allowed {
		t.Fatal("event handler did not stop propagation")
	}
	eventResult := api("describe", nil)
	assertResult(eventResult, "fixture/hello/5/test.static-python:hello")
	failure := api("describe", map[string]any{"count": int64(-1)})
	if failure["success"] != false || failure["result"] != "count must be nonnegative" {
		t.Fatalf("exception payload: %v", failure)
	}
	if schema := request(http.MethodGet, configPath+"/schema", "", http.StatusOK); !strings.Contains(schema, "Greeting") {
		t.Fatal(schema)
	}
	request(http.MethodPut, configPath, `{"config":{"greeting":{"message":"after"}}}`, http.StatusOK)
	updated := api("describe", nil)
	assertResult(updated, "fixture/after/5/test.static-python:after")
	compareStaticWithSDK(t, source, first["result"], eventResult["result"], failure["result"], updated["result"])
	request(http.MethodPost, configPath+"/toggle", "{}", http.StatusOK)
	if len(host.ListPlugins()) != 0 {
		t.Fatal("disabled plugin is still registered")
	}
	request(http.MethodPost, configPath+"/toggle", "{}", http.StatusOK)
	assertResult(api("describe", nil), "fixture/after/4/test.static-python:after")

	pluginDir, err = pluginmarket.FindInstalledPlugin(filepath.Join(instance, "plugins"), staticPluginID)
	if err != nil || pluginDir == "" {
		t.Fatalf("installed plugin: %q %v", pluginDir, err)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		runNativePluginCommand(t, dir, "git", append([]string{"-c", "user.name=Static Test", "-c", "user.email=test@example.invalid"}, args...)...)
	}
	git(source, "init", "-b", "main")
	commit := func() {
		git(source, "add", "--", "_manifest.json", "plugin.py", "settings.py")
		git(source, "commit", "-m", "Update test plugin")
	}
	commit()
	git(pluginDir, "init", "-b", "main")
	git(pluginDir, "config", "core.autocrlf", "true")
	git(pluginDir, "remote", "add", "origin", source)
	git(pluginDir, "config", "url."+filepath.ToSlash(source)+".insteadOf", "https://example.invalid/static-plugin")
	git(pluginDir, "fetch", "origin", "main")
	git(pluginDir, "reset", "--mixed", "origin/main")
	body := `{"plugin_id":"` + staticPluginID + `"}`
	version("1.1.0")
	write("plugin.py", strings.Replace(staticPluginSource, "fixture/", "updated/", 1))
	commit()
	request(http.MethodPost, "/update", body, http.StatusOK)
	assertResult(api("describe", nil), "updated/after/4/test.static-python:after")
	loaded := host.ListPlugins()[0]
	if loaded.PluginVersion != "1.1.0" || loaded.GoArtifactDigest == records[0].GoArtifactDigest {
		t.Fatalf("upgrade did not switch artifacts: %v", loaded)
	}
	version("1.2.0")
	write("plugin.py", "import importlib\n"+staticPluginSource)
	commit()
	activeSource := filepath.Join(pluginDir, "plugin.py")
	before, err := os.Stat(activeSource)
	if err != nil {
		t.Fatal(err)
	}
	if failed := request(http.MethodPost, "/update", body, http.StatusConflict); !strings.Contains(failed, "plugin.py:1:") {
		t.Fatal(failed)
	}
	if after, err := os.Stat(activeSource); err != nil || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("failed preflight modified live source: %v %v", after, err)
	}
	if state := webuiplugin.DefaultProgressHub().Snapshot(); state.Stage != "error" {
		t.Fatalf("upgrade progress: %v", state)
	}
	assertResult(api("describe", nil), "updated/after/4/test.static-python:after")
	if now := host.ListPlugins()[0]; now.GoArtifactDigest != loaded.GoArtifactDigest {
		t.Fatal("failed upgrade replaced the artifact")
	}
	if current, err := artifact.ReadManifest(pluginDir); err != nil || current.Version != "1.1.0" {
		t.Fatalf("installed source: %v %v", current, err)
	}
	request(http.MethodPost, "/uninstall", body, http.StatusOK)
	if len(host.ListPlugins()) != 0 {
		t.Fatal("uninstalled plugin is still registered")
	}
}

func compareStaticWithSDK(t *testing.T, source string, expected ...any) {
	t.Helper()
	python := os.Getenv("MAIGO_TEST_MAIBOT_PYTHON")
	if python == "" {
		relative := filepath.Join("..", "..", "MaiBot", ".venv", "bin", "python")
		if runtime.GOOS == "windows" {
			relative = filepath.Join("..", "..", "MaiBot", ".venv", "Scripts", "python.exe")
		}
		if _, err := os.Stat(relative); err != nil {
			t.Log("本机 MaiBot SDK 源码对照跳过")
			return
		}
		python = relative
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, python, "-B", "-c", staticSDKOracle, source, t.TempDir())
	raw, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("MaiBot SDK oracle: %v %s", err, raw)
	}
	var actual []any
	if err := json.Unmarshal(raw, &actual); err != nil {
		t.Fatalf("MaiBot SDK oracle output: %v %s", err, raw)
	}
	if len(actual) != len(expected) {
		t.Fatalf("SDK output: %v", actual)
	}
	for i, value := range actual {
		if value != expected[i] {
			t.Fatalf("SDK case %d: %v, Go output %v", i, value, expected[i])
		}
	}
}

const staticPluginManifest = `{
  "manifest_version":2,"id":"test.static-python","version":"<version>","name":"Static fixture",
  "description":"Static lifecycle and SDK equivalence","author":{"name":"Test","url":"https://example.invalid"},
  "license":"MIT","urls":{"repository":"https://example.invalid/static-plugin"},
  "host_application":{"min_version":"1.0.0","max_version":"999.999.999"},
  "sdk":{"min_version":"2.23.0","max_version":"2.99.99"},
  "capabilities":["fixture.echo"],"dependencies":[],
  "i18n":{"default_locale":"en","supported_locales":["en"]}
}`

const staticSettings = `from maibot_sdk import Field, PluginConfigBase

class Plugin(PluginConfigBase):
    enabled: bool = Field(default=False)
    config_version: str = Field(default="1.0.0")

class Greeting(PluginConfigBase):
    __ui_label__ = "Greeting"
    message: str = Field(default="hello", description="Greeting message")

class Settings(PluginConfigBase):
    plugin: Plugin = Field(default_factory=Plugin)
    greeting: Greeting = Field(default_factory=Greeting)
`

const staticPluginSource = `from pathlib import Path
from maibot_sdk import API, EventHandler, MaiBotPlugin
from maibot_sdk.types import EventType
from .settings import Settings

class StaticPlugin(MaiBotPlugin):
    config_model = Settings

    def __init__(self):
        super().__init__()
        self.event_count: int = 0

    def state_path(self):
        return Path(self.ctx.paths.data_dir) / "state.txt"

    async def on_load(self):
        target = self.state_path()
        if not target.exists():
            target.write_text(self.config.greeting.message)

    async def on_config_update(self, scope, config_data, version):
        if scope == "self":
            self.state_path().write_text(self.config.greeting.message)

    @API("describe")
    async def describe(self, count: int = 2):
        if count < 0:
            raise ValueError("count must be nonnegative")
        result = 0
        for index in range(count):
            result += 2
        saved = self.state_path().read_text()
        reply = await self.ctx.call_capability("fixture.echo", value=saved)
        return f"fixture/{saved}/{result + self.event_count}/{reply}"

    @EventHandler("seen", event_type=EventType.ON_MESSAGE, intercept_message=True)
    async def seen(self, **kwargs):
        self.event_count += 1
        return {"blocked": True}

def create_plugin() -> StaticPlugin:
    return StaticPlugin()
`

const staticSDKOracle = `import asyncio
import importlib.util
import json
import sys
from pathlib import Path
from maibot_sdk.context import PluginContext, PluginPaths

source, data = map(Path, sys.argv[1:])
spec = importlib.util.spec_from_file_location("static_plugin", source / "plugin.py", submodule_search_locations=[str(source)])
module = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = module
spec.loader.exec_module(module)

async def call(method, plugin_id, payload, timeout_ms=None):
    return "test.static-python:" + payload["args"]["value"]

async def verify():
    plugin = module.create_plugin()
    plugin._set_context(PluginContext("test.static-python", rpc_call=call, paths=PluginPaths(data, data)))
    plugin.set_plugin_config(plugin.build_default_config())
    await plugin.on_load()
    first = await plugin.describe(3)
    assert (await plugin.seen())["blocked"]
    second = await plugin.describe()
    try:
        await plugin.describe(-1)
    except ValueError as error:
        failure = str(error)
    config = plugin.build_default_config()
    config["greeting"]["message"] = "after"
    plugin.set_plugin_config(config)
    await plugin.on_config_update("self", config, "1.0.0")
    print(json.dumps([first, second, failure, await plugin.describe()]))

asyncio.run(verify())
`
