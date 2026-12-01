package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"MaiGo/internal/plugin_runtime/capabilities"
	"MaiGo/plugins/sdk"
	"MaiGo/plugins/snowluma_adapter/driver"

	"go.uber.org/zap"
)

//go:embed _manifest.json
var manifest []byte

func main() {
	logger, err := zap.NewProduction()
	if err == nil {
		zap.ReplaceGlobals(logger)
		defer logger.Sync()
	}
	if err := sdk.Serve(newPlugin()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newPlugin() sdk.Plugin {
	var info struct{ ID, Version string }
	if err := json.Unmarshal(manifest, &info); err != nil {
		panic(err)
	}
	runtime := &adapterRuntime{}
	apis := apiComponents{}
	snowluma.RegisterLocalAPIs(apis, nil)
	names := make([]string, 0, len(apis))
	for name := range apis {
		names = append(names, name)
	}
	sort.Strings(names)
	components := []sdk.Component{{Type: "MESSAGE_GATEWAY", Name: snowluma.GatewayName,
		Metadata: map[string]any{"route_type": snowluma.RouteTypeDuplex, "platform": snowluma.PlatformQQ, "description": "OneBot v11 双向消息网关"},
		Invoke:   runtime.send}}
	for _, name := range names {
		components = append(components, apis[name])
	}
	components = append(components, runtime.toolComponents()...)
	return sdk.Plugin{
		Metadata: sdk.Metadata{ID: info.ID, Version: info.Version, Components: components,
			DefaultConfig: snowluma.DefaultConfigMap(), ConfigSchema: snowluma.ConfigSchemaMap()},
		OnLoad: runtime.configure, OnUnload: runtime.unload,
		OnConfigUpdate: func(ctx *sdk.Context, scope string, config map[string]any, _ string) error {
			if scope != "self" {
				return nil
			}
			next := *ctx
			next.Config = config
			return runtime.configure(&next)
		},
		ValidateConfig: func(config map[string]any) (map[string]any, error) {
			settings, err := snowluma.ParseSettings(config)
			if err != nil {
				return nil, err
			}
			return snowluma.SettingsToMap(settings), nil
		},
		ConfigWidgets: runtime.widgets,
	}
}

type apiComponents map[string]sdk.Component

func (apis apiComponents) SetAPILocalHandler(name, pluginID string, metadata map[string]any, handler func(context.Context, string, string, map[string]any) (any, error)) bool {
	apis[name] = sdk.Component{Type: "API", Name: name, Metadata: metadata,
		Invoke: func(ctx *sdk.Context, args map[string]any) (any, error) { return handler(ctx, pluginID, name, args) }}
	return true
}

func (apiComponents) RemoveAPIsByPlugin(string) int { return 0 }

type adapterRuntime struct {
	lifecycle sync.Mutex
	mu        sync.RWMutex
	adapter   *snowluma.Adapter
	cancel    context.CancelFunc
	done      chan struct{}
}

func (r *adapterRuntime) current() *snowluma.Adapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.adapter
}

func (r *adapterRuntime) configure(ctx *sdk.Context) error {
	settings, err := snowluma.ParseSettings(ctx.Config)
	if err != nil {
		return err
	}
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	if err := r.stop(ctx); err != nil {
		return err
	}
	if !settings.Plugin.Enabled {
		return nil
	}
	host := *ctx
	runCtx, cancel := context.WithCancel(context.Background())
	host.Context = runCtx
	adapter := snowluma.NewAdapter(settings, &snowluma.HostHooks{
		Inbound:      gatewaySink{host: host},
		BanStatePath: filepath.Join(filepath.Dir(ctx.SourceDir), "data", "napcat_adapter", "ban_state.json"),
		ReportGatewayState: func(callCtx context.Context, state *snowluma.RuntimeState) error {
			ready, account, scope, profile, _ := state.SnapshotForReport()
			if ready {
				callback := host
				callback.Context = callCtx
				if adapter := r.current(); adapter != nil {
					r.updateTools(&callback, adapter)
				}
			}
			return updateGateway(host, callCtx, ready, account, scope, profile)
		},
		ReportStatusBadges: func(badges []any) error {
			callCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			callback := host
			callback.Context = callCtx
			_, err := hostCall(&callback, capabilities.CapRuntimeSetStatusBadges, map[string]any{"badges": badges})
			return err
		},
	})
	r.mu.Lock()
	r.adapter = adapter
	r.mu.Unlock()
	r.cancel = cancel
	r.done = make(chan struct{})
	go r.start(&host, adapter, r.done)
	return nil
}

func (r *adapterRuntime) start(host *sdk.Context, adapter *snowluma.Adapter, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if host.Err() != nil {
			return
		}
		if err := updateGateway(*host, host, false, "", "", ""); err == nil {
			r.updateTools(host, adapter)
			if err := adapter.Start(host); err != nil && host.Err() == nil {
				zap.L().Error("OneBot 适配器启动失败", zap.Error(err))
			}
			return
		}
		select {
		case <-ticker.C:
		case <-host.Done():
			return
		}
	}
}

func (r *adapterRuntime) unload(ctx *sdk.Context) error {
	r.lifecycle.Lock()
	defer r.lifecycle.Unlock()
	return r.stop(ctx)
}

func (r *adapterRuntime) stop(ctx *sdk.Context) error {
	adapter := r.current()
	if adapter == nil {
		return nil
	}
	r.cancel()
	select {
	case <-r.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := adapter.Stop(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	r.adapter = nil
	r.mu.Unlock()
	return updateGateway(*ctx, ctx, false, "", "", "")
}
