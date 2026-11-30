package pluginmarket

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"MaiGo/internal/plugin_runtime"
)

// NewRuntimeCoordinator 用插件运行时 Host 构造安装链所需的运行时协调器
func NewRuntimeCoordinator(host *pluginruntime.Host) RuntimeCoordinator {
	return &runtimeHostAdapter{host: host}
}

// runtimeHostAdapter 把 pluginruntime.Host 适配为 RuntimeCoordinator
type runtimeHostAdapter struct {
	host *pluginruntime.Host
}

// ActivateInstalledPlugin 通过宿主加载已校验的插件版本。
func (a *runtimeHostAdapter) ActivateInstalledPlugin(ctx context.Context, pluginID string) error {
	if a == nil || a.host == nil {
		return nil
	}
	if !a.host.ManagesGoPlugin(pluginID) && !a.host.HasPluginBackend(pluginID) {
		handled, err := a.host.EnsurePythonBridgePlugin(ctx, pluginID)
		if err != nil {
			return err
		}
		if !handled {
			return fmt.Errorf("插件 %s 需要 python_bridge 运行时，当前 gRPC Bridge 未启用或插件未启用", pluginID)
		}
	}
	result, err := a.host.ReloadPlugins(ctx, []string{pluginID}, "install", nil)
	if err != nil {
		return err
	}
	if !result.Success {
		return fmt.Errorf("插件加载失败：%s", formatFailedPlugins(result.FailedPlugins))
	}
	return nil
}

func (a *runtimeHostAdapter) PrepareGoPlugin(ctx context.Context, source string) error {
	if a == nil || a.host == nil {
		return fmt.Errorf("Go 插件宿主未就绪")
	}
	return a.host.PrepareGoPlugin(ctx, source)
}

func (a *runtimeHostAdapter) RestoreGoPlugin(ctx context.Context, pluginID string) error {
	_, err := a.host.ApplyPluginConfig(ctx, pluginID)
	return err
}

func (s *Service) restoreGoPluginRuntime(ctx context.Context, pluginID string, filesErr error) error {
	if filesErr != nil {
		return filesErr
	}
	runtime, ok := s.runtimeCoordinator().(interface {
		RestoreGoPlugin(context.Context, string) error
	})
	if !ok {
		return nil
	}
	return runtime.RestoreGoPlugin(ctx, pluginID)
}

func (s *Service) prepareGoPlugin(ctx context.Context, source string) error {
	runtime, ok := s.runtimeCoordinator().(interface {
		PrepareGoPlugin(context.Context, string) error
	})
	if !ok {
		return conflictError("Go 插件宿主未就绪")
	}
	if err := runtime.PrepareGoPlugin(ctx, source); err != nil {
		return badRequestError("Go 插件校验失败：%s", err.Error())
	}
	return nil
}

// UnloadPlugins 停止指定插件并返回已停止列表
func (a *runtimeHostAdapter) UnloadPlugins(ctx context.Context, pluginIDs []string, reason string) ([]string, error) {
	if a == nil || a.host == nil {
		return nil, nil
	}
	result, err := a.host.UnloadPlugins(ctx, pluginIDs, reason)
	if err != nil {
		return nil, err
	}
	if !result.Success {
		return result.UnloadedPlugins, fmt.Errorf("插件卸载失败：%s", formatFailedPlugins(result.FailedPlugins))
	}
	return result.UnloadedPlugins, nil
}

// ReloadPluginsGlobally 重新加载指定插件，失败时返回 false
func (a *runtimeHostAdapter) ReloadPluginsGlobally(ctx context.Context, pluginIDs []string, reason string) (bool, error) {
	if a == nil || a.host == nil {
		return false, nil
	}
	result, err := a.host.ReloadPlugins(ctx, pluginIDs, reason, nil)
	if err != nil {
		return false, err
	}
	return result.Success, nil
}

// formatFailedPlugins 输出失败插件与原因，便于安装链错误信息定位
func formatFailedPlugins(failed map[string]string) string {
	if len(failed) == 0 {
		return "运行时未返回失败详情"
	}
	names := make([]string, 0, len(failed))
	for name := range failed {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+": "+failed[name])
	}
	return strings.Join(parts, "; ")
}
