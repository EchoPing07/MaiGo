package host

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"MaiGo/internal/plugin_runtime/protocol"
	chinesetypo "MaiGo/plugins/built_in/chinese_typo"
)

// pluginBatchTimeoutMS 批量插件操作超时；MaiBot 使用 max(runner_spawn_timeout*1000, 10000)
const pluginBatchTimeoutMS int64 = 30000

// ReloadPluginsResult 对齐 protocol.envelope.ReloadPluginsResultPayload
type ReloadPluginsResult struct {
	Success                   bool              `json:"success"`
	RequestedPluginIDs        []string          `json:"requested_plugin_ids"`
	ReloadedPlugins           []string          `json:"reloaded_plugins"`
	UnloadedPlugins           []string          `json:"unloaded_plugins"`
	InactivePlugins           []string          `json:"inactive_plugins"`
	ExplicitlyDisabledPlugins []string          `json:"explicitly_disabled_plugins"`
	FailedPlugins             map[string]string `json:"failed_plugins"`
}

// UnloadPluginsResult 对齐 protocol.envelope.UnloadPluginsResultPayload
type UnloadPluginsResult struct {
	Success            bool              `json:"success"`
	RequestedPluginIDs []string          `json:"requested_plugin_ids"`
	UnloadedPlugins    []string          `json:"unloaded_plugins"`
	FailedPlugins      map[string]string `json:"failed_plugins"`
}

// ReloadPlugins 批量重载插件，对齐 supervisor.reload_plugins：
// 空列表表示当前已注册的全部插件；每个插件按其运行时后端重载。
func (h *Host) ReloadPlugins(ctx context.Context, pluginIDs []string, reason string, externalAvailablePlugins map[string]string) (ReloadPluginsResult, error) {
	ids := normalizePluginIDs(pluginIDs)
	if len(ids) == 0 {
		for _, rec := range h.ListPlugins() {
			ids = append(ids, rec.PluginID)
		}
		sort.Strings(ids)
	}
	if len(ids) == 0 {
		return ReloadPluginsResult{Success: true, RequestedPluginIDs: []string{}, FailedPlugins: map[string]string{}}, nil
	}
	if len(ids) == 1 {
		result, err := h.ReloadPlugin(ctx, ids[0], reason, externalAvailablePlugins)
		if err != nil {
			return ReloadPluginsResult{}, err
		}
		reloaded := ReloadPluginsResult{
			Success:                   result.Success,
			RequestedPluginIDs:        ids,
			ReloadedPlugins:           result.ReloadedPlugins,
			UnloadedPlugins:           result.UnloadedPlugins,
			InactivePlugins:           result.InactivePlugins,
			ExplicitlyDisabledPlugins: result.ExplicitlyDisabledPlugins,
			FailedPlugins:             result.FailedPlugins,
		}
		h.rememberReloadStatuses(reloaded)
		return reloaded, nil
	}
	merged := ReloadPluginsResult{
		Success:            true,
		RequestedPluginIDs: ids,
		FailedPlugins:      map[string]string{},
	}
	for _, id := range ids {
		result, err := h.ReloadPlugin(ctx, id, reason, externalAvailablePlugins)
		if err != nil {
			merged.Success = false
			merged.FailedPlugins[id] = err.Error()
			continue
		}
		merged.Success = merged.Success && result.Success
		merged.ReloadedPlugins = append(merged.ReloadedPlugins, result.ReloadedPlugins...)
		merged.UnloadedPlugins = append(merged.UnloadedPlugins, result.UnloadedPlugins...)
		merged.InactivePlugins = append(merged.InactivePlugins, result.InactivePlugins...)
		merged.ExplicitlyDisabledPlugins = append(merged.ExplicitlyDisabledPlugins, result.ExplicitlyDisabledPlugins...)
		for pluginID, failure := range result.FailedPlugins {
			merged.FailedPlugins[pluginID] = failure
		}
	}
	h.rememberReloadStatuses(merged)
	return merged, nil
}

// rememberReloadStatuses 记录热加载/卸载结果，供 /plugins/installed 立即反映
func (h *Host) rememberReloadStatuses(result ReloadPluginsResult) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.runtimeLoadStatuses == nil {
		h.runtimeLoadStatuses = make(map[string]string)
	}
	for _, pluginID := range result.ReloadedPlugins {
		h.runtimeLoadStatuses[pluginID] = "success"
	}
	for _, pluginID := range result.UnloadedPlugins {
		h.runtimeLoadStatuses[pluginID] = "inactive"
	}
	for _, pluginID := range result.InactivePlugins {
		h.runtimeLoadStatuses[pluginID] = "inactive"
	}
	for _, pluginID := range result.ExplicitlyDisabledPlugins {
		h.runtimeLoadStatuses[pluginID] = "inactive"
	}
	for pluginID := range result.FailedPlugins {
		h.runtimeLoadStatuses[pluginID] = "failed"
	}
	h.mu.Unlock()
	h.notifyStatusChanges()
}

// UnloadPlugins 批量卸载插件，对齐 supervisor.unload_plugins。
func (h *Host) UnloadPlugins(ctx context.Context, pluginIDs []string, reason string) (UnloadPluginsResult, error) {
	ids := normalizePluginIDs(pluginIDs)
	if strings.TrimSpace(reason) == "" {
		reason = "manual"
	}
	result := UnloadPluginsResult{Success: true, RequestedPluginIDs: ids, FailedPlugins: map[string]string{}}
	for _, id := range ids {
		if id == chinesetypo.PluginID {
			h.pluginFileUpdateMu.Lock()
			h.stopBuiltinTypoLocked()
			h.pluginFileUpdateMu.Unlock()
		} else if err := h.unloadSinglePlugin(ctx, id, reason); err != nil {
			result.Success = false
			result.FailedPlugins[id] = err.Error()
			continue
		}
		result.UnloadedPlugins = append(result.UnloadedPlugins, id)
	}
	h.rememberUnloadedStatuses(result.UnloadedPlugins)
	return result, nil
}

// unloadSinglePlugin 卸载单个 Go 原生或 gRPC Bridge 插件。
func (h *Host) unloadSinglePlugin(ctx context.Context, pluginID, reason string) error {
	if h.ManagesGoPlugin(pluginID) {
		return h.unloadGoPlugin(ctx, pluginID)
	}
	backend := h.pluginBackendFor(pluginID)
	if backend == nil {
		return fmt.Errorf("插件 %s 运行时未连接", pluginID)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "manual"
	}
	resp, err := backend.SendRequest(ctx, protocol.MethodPluginDeactivate, pluginID, map[string]any{
		"plugin_id": pluginID,
		"reason":    reason,
	}, pluginBatchTimeoutMS)
	if err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("%s", envelopeErrorMessage(resp.Error, "插件卸载失败"))
	}
	if _, err := h.UnregisterPluginDeclaration(pluginID, reason); err != nil {
		return err
	}
	_ = h.ApplyWebUIExtension(pluginID, nil)
	return nil
}

// rememberUnloadedStatuses 记录批量卸载结果，供 /plugins/installed 立即反映
func (h *Host) rememberUnloadedStatuses(pluginIDs []string) {
	if h == nil || len(pluginIDs) == 0 {
		return
	}
	h.mu.Lock()
	if h.runtimeLoadStatuses == nil {
		h.runtimeLoadStatuses = make(map[string]string)
	}
	for _, pluginID := range pluginIDs {
		h.runtimeLoadStatuses[pluginID] = "inactive"
	}
	h.mu.Unlock()
	h.notifyStatusChanges()
}

func normalizePluginIDs(pluginIDs []string) []string {
	seen := make(map[string]struct{}, len(pluginIDs))
	out := make([]string, 0, len(pluginIDs))
	for _, id := range pluginIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}
