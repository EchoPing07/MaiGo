package test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	pluginruntime "MaiGo/internal/plugin_runtime"
	"MaiGo/internal/plugin_runtime/artifact"
)

const gatewayPluginID = "test.gateway-go"

func TestNativeGoPluginGatewayCallbacks(t *testing.T) {
	t.Setenv("MAIBOT_PLUGIN_DIRS", "")
	instance := t.TempDir()
	writeNativeGatewayPlugin(t, filepath.Join(instance, "plugins"))

	port := &recordingGatewayPort{}
	host := pluginruntime.NewHost()
	host.SetInstanceRoot(instance)
	host.SetMessageGatewayPort(port)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := host.Stop(ctx); err != nil {
			t.Error(err)
		}
	})

	host.StartGoPlugins(t.Context())
	if host.LoadedPluginVersions()[gatewayPluginID] != "1.0.0" {
		t.Fatalf("gateway plugin did not load: %v", host.PluginLoadFailureReasons())
	}

	configure, err := host.InvokeAPI(t.Context(), gatewayPluginID, "configure", nil, 5000)
	if err != nil || configure.Error != nil {
		t.Fatalf("configure: %+v %v", configure, err)
	}
	state, ok := configure.Payload["result"].(map[string]any)
	if !ok || state["ready"] != true {
		t.Fatalf("unexpected gateway state: %+v", configure.Payload)
	}
	routeKey, _ := state["route_key"].(map[string]any)
	if routeKey["account_id"] != "bot-1" || routeKey["platform"] != "fixture" {
		t.Fatalf("unexpected route key: %v", state)
	}
	registered := port.registeredSpecs()
	if len(registered) != 1 || registered[0].PluginID != gatewayPluginID || registered[0].GatewayName != "fixture" {
		t.Fatalf("gateway driver not registered: %+v", registered)
	}

	routed, err := host.InvokeAPI(t.Context(), gatewayPluginID, "route", nil, 5000)
	if err != nil || routed.Error != nil {
		t.Fatalf("route: %+v %v", routed, err)
	}
	result, ok := routed.Payload["result"].(map[string]any)
	if !ok || result["accepted"] != true {
		t.Fatalf("inbound message rejected: %+v", routed.Payload)
	}
	inbound := port.inboundMessages()
	if len(inbound) != 1 {
		t.Fatalf("expected one inbound message, got %d", len(inbound))
	}
	if inbound[0]["content"] != "hello" || inbound[0]["platform"] != "fixture" || inbound[0]["account_id"] != "bot-1" {
		t.Fatalf("unexpected inbound message: %+v", inbound[0])
	}
	large := strings.Repeat("x", 17<<20)
	echo, err := host.InvokeAPI(t.Context(), gatewayPluginID, "echo", map[string]any{"value": large}, 15000)
	if err != nil || echo.Error != nil || echo.Payload["result"] != large {
		t.Fatalf("large frame round trip failed: transport=%v response=%v", err, echo.Error)
	}
}

func writeNativeGatewayPlugin(t *testing.T, pluginsDir string) {
	t.Helper()
	if err := os.MkdirAll(pluginsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	plugin := filepath.Join(pluginsDir, "gateway_go")
	if err := os.Mkdir(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module gateway.fixture\n\ngo 1.26.5\n\nrequire MaiGo v0.0.0\nreplace MaiGo => %q\n", filepath.ToSlash(root))
	manifest := fmt.Sprintf(`{
		"manifest_version": 2, "id": "%s", "version": "1.0.0", "name": "Gateway fixture",
		"description": "Exercises host gateway callbacks", "author": {"name":"Test","url":"https://example.invalid"},
		"license": "MIT", "urls": {"repository":"https://example.invalid/gateway"},
		"host_application": {"min_version":"1.0.0","max_version":"999.999.999"},
		"sdk": {"min_version":"2.23.0","max_version":"2.99.99"},
		"dependencies": [], "capabilities": [],
		"i18n": {"default_locale":"zh-CN","supported_locales":["zh-CN"]}
	}`, gatewayPluginID)
	for name, content := range map[string]string{"_manifest.json": manifest, "go.mod": goMod, "main.go": nativeGatewayPluginFixture} {
		if err := os.WriteFile(filepath.Join(plugin, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	executable := artifact.NativeEntrypoint(plugin)
	if err := os.MkdirAll(filepath.Dir(executable), 0o755); err != nil {
		t.Fatal(err)
	}
	runNativePluginCommand(t, plugin, "go", "build", "-o", executable, ".")
}

type recordingGatewayPort struct {
	mu         sync.Mutex
	specs      []pluginruntime.PluginGatewayDriverSpec
	registered map[string]struct{}
	inbound    []map[string]any
}

func (p *recordingGatewayPort) RegisterPluginGatewayDriver(_ context.Context, spec pluginruntime.PluginGatewayDriverSpec) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.specs = append(p.specs, spec)
	if p.registered == nil {
		p.registered = map[string]struct{}{}
	}
	p.registered[spec.PluginID+"\x00"+spec.GatewayName] = struct{}{}
	return nil
}

func (p *recordingGatewayPort) RegisterNativeGatewayDriver(context.Context, pluginruntime.NativeGatewayDriverSpec) error {
	return nil
}

func (p *recordingGatewayPort) UnregisterPluginGatewayDriver(_ context.Context, pluginID, gatewayName string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.registered, pluginID+"\x00"+gatewayName)
	return nil
}

func (p *recordingGatewayPort) ReceiveExternalMessage(context.Context, map[string]any) error {
	return nil
}

func (p *recordingGatewayPort) SendMessageToExternal(context.Context, map[string]any, bool) (bool, error) {
	return true, nil
}

func (p *recordingGatewayPort) ReceiveGatewayMessage(_ context.Context, request pluginruntime.PluginGatewayInboundRequest, message map[string]any) (bool, map[string]any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inbound = append(p.inbound, message)
	return true, map[string]any{
		"platform":   request.Platform,
		"account_id": request.AccountID,
		"scope":      request.Scope,
	}, nil
}

func (p *recordingGatewayPort) registeredSpecs() []pluginruntime.PluginGatewayDriverSpec {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]pluginruntime.PluginGatewayDriverSpec(nil), p.specs...)
}

func (p *recordingGatewayPort) inboundMessages() []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]map[string]any(nil), p.inbound...)
}

const nativeGatewayPluginFixture = `package main

import "MaiGo/plugins/sdk"

func main() {
	err := sdk.Serve(sdk.Plugin{
		Metadata: sdk.Metadata{
			ID: "test.gateway-go", Version: "1.0.0",
			Components: []sdk.Component{
				{Type: "API", Name: "echo", Invoke: func(_ *sdk.Context, args map[string]any) (any, error) { return args["value"], nil }},
				{Type: "MESSAGE_GATEWAY", Name: "fixture", Metadata: map[string]any{"route_type": "duplex"},
					Invoke: func(*sdk.Context, map[string]any) (any, error) { return map[string]any{"success": true}, nil }},
				{Type: "API", Name: "configure", Invoke: func(ctx *sdk.Context, _ map[string]any) (any, error) {
					return ctx.UpdateMessageGatewayState(map[string]any{
						"gateway_name": "fixture", "ready": true, "platform": "fixture", "account_id": "bot-1",
					})
				}},
				{Type: "API", Name: "route", Invoke: func(ctx *sdk.Context, _ map[string]any) (any, error) {
					accepted, routeKey, err := ctx.RouteMessage(map[string]any{"content": "hello", "message_id": "m1"},
						sdk.RouteMessageOptions{GatewayName: "fixture", ExternalMessageID: "ext-1"})
					if err != nil {
						return nil, err
					}
					return map[string]any{"accepted": accepted, "route_key": routeKey}, nil
				}},
			},
		},
	})
	if err != nil {
		panic(err)
	}
}
`
