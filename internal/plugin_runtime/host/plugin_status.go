package host

import (
	"strings"

	"MaiGo/internal/platform_io"
	chinesetypo "MaiGo/plugins/built_in/chinese_typo"
)

// LoadedPluginIDs 返回已注册插件 ID，对齐 get_loaded_plugin_ids
func (h *Host) LoadedPluginIDs() []string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.plugins))
	for pluginID := range h.plugins {
		out = append(out, pluginID)
	}
	return out
}

// LoadedPluginIDsByType 按插件类型过滤，对齐 get_loaded_plugin_ids_by_type
func (h *Host) LoadedPluginIDsByType(pluginType string) []string {
	if h == nil {
		return nil
	}
	pluginType = strings.TrimSpace(pluginType)
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0)
	for pluginID, rec := range h.plugins {
		if pluginType == "" || rec.PluginType == pluginType {
			out = append(out, pluginID)
		}
	}
	return out
}

// LoadedPluginVersions 返回已完成初始化的可用插件版本映射
func (h *Host) LoadedPluginVersions() map[string]string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]string, len(h.plugins))
	for pluginID, rec := range h.plugins {
		nativeLoaded := rec.GoArtifactDigest != "" || (pluginID == chinesetypo.PluginID && h.chineseTypo.Load() != nil)
		if (h.runtimeLoadStatuses[pluginID] == "success" || nativeLoaded) && rec.ConfigError == "" {
			out[pluginID] = rec.PluginVersion
		}
	}
	return out
}

// PluginConfigError 返回插件配置解析错误
func (h *Host) PluginConfigError(pluginID string) string {
	if h == nil {
		return ""
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.plugins[strings.TrimSpace(pluginID)].ConfigError
}

// GetConfigReloadSubscribers 返回订阅指定全局配置广播的插件，scope 仅 bot/model
func (h *Host) GetConfigReloadSubscribers(scope string) []string {
	if h == nil {
		return nil
	}
	scope = strings.TrimSpace(scope)
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0)
	for pluginID, rec := range h.plugins {
		for _, subscribed := range rec.ConfigReloadSubscriptions {
			if subscribed == scope {
				out = append(out, pluginID)
				break
			}
		}
	}
	return out
}

// SetAdapterMigrationErrors 记录适配器迁移失败原因，只隔离相关插件
func (h *Host) SetAdapterMigrationErrors(reasons map[string]string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.adapterMigrationErrors = make(map[string]string, len(reasons))
	for pluginID, reason := range reasons {
		h.adapterMigrationErrors[pluginID] = reason
	}
	h.mu.Unlock()
}

// adapterMigrationReasons 返回迁移失败原因副本
func (h *Host) adapterMigrationReasons() map[string]string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]string, len(h.adapterMigrationErrors))
	for pluginID, reason := range h.adapterMigrationErrors {
		out[pluginID] = reason
	}
	return out
}

// SetNativeInProcessReason 记录进程内 Go 适配器已可承接原因；仅 Register 可承接后调用
func (h *Host) SetNativeInProcessReason(pluginID, reason string) {
	if h == nil {
		return
	}
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return
	}
	if strings.TrimSpace(reason) == "" {
		reason = "已由进程内 Go 适配器承接"
	}
	h.mu.Lock()
	if h.nativeInProcessReasons == nil {
		h.nativeInProcessReasons = map[string]string{}
	}
	h.nativeInProcessReasons[pluginID] = reason
	h.mu.Unlock()
}

// ClearNativeInProcessReason 清除进程内承接原因；teardown 后调用并立刻再 Sync
func (h *Host) ClearNativeInProcessReason(pluginID string) {
	if h == nil {
		return
	}
	pluginID = strings.TrimSpace(pluginID)
	h.mu.Lock()
	delete(h.nativeInProcessReasons, pluginID)
	h.mu.Unlock()
}

// nativeInProcessReasonsSnapshot 返回进程内承接原因副本
func (h *Host) nativeInProcessReasonsSnapshot() map[string]string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]string, len(h.nativeInProcessReasons))
	for pluginID, reason := range h.nativeInProcessReasons {
		out[pluginID] = reason
	}
	return out
}

// SetBlockedPluginReasons 记录依赖阻塞原因，对齐 set_blocked_plugin_reasons
func (h *Host) SetBlockedPluginReasons(reasons map[string]string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.blockedReasons = make(map[string]string, len(reasons))
	for pluginID, reason := range reasons {
		h.blockedReasons[pluginID] = reason
	}
	h.mu.Unlock()
	h.notifyStatusChanges()
}

// BlockedPluginReasons 返回依赖阻塞原因副本
func (h *Host) BlockedPluginReasons() map[string]string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]string, len(h.blockedReasons))
	for pluginID, reason := range h.blockedReasons {
		out[pluginID] = reason
	}
	return out
}

// PluginLoadStatuses 返回 plugin_id → success/failed/inactive
func (h *Host) PluginLoadStatuses() map[string]string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.pluginLoadStatusesLocked()
}

func (h *Host) pluginLoadStatusesLocked() map[string]string {
	out := make(map[string]string, len(h.plugins))
	for pluginID := range h.plugins {
		out[pluginID] = "success"
	}
	for pluginID, status := range h.runtimeLoadStatuses {
		if status != "" {
			out[pluginID] = status
		}
	}
	for pluginID, rec := range h.plugins {
		if rec.GoArtifactDigest != "" {
			out[pluginID] = "success"
		}
		if rec.ConfigError != "" {
			out[pluginID] = "failed"
		}
	}
	for pluginID := range h.goPluginLoadFailures {
		out[pluginID] = "failed"
	}
	h.applyNativeUIDisguiseLocked(out)
	return out
}

// applyNativeUIDisguiseLocked 将 nativeInProcessReasons 中的插件改写为 success/inactive，
// 阻断原因仍由 blockedReasons 负责，此处只影响 WebUI 状态
func (h *Host) applyNativeUIDisguiseLocked(statuses map[string]string) {
	if len(h.nativeInProcessReasons) == 0 {
		return
	}
	for pluginID := range h.nativeInProcessReasons {
		if rec, ok := h.plugins[pluginID]; ok && strings.TrimSpace(rec.ConfigError) != "" {
			statuses[pluginID] = "failed"
			continue
		}
		if status, ok := h.runtimeLoadStatuses[pluginID]; ok && status != "" {
			statuses[pluginID] = status
			continue
		}
		if (pluginID == chinesetypo.PluginID && h.chineseTypo.Load() != nil) || platformio.DefaultNativeRuntime().IsStarted(pluginID) {
			statuses[pluginID] = "success"
			continue
		}
		statuses[pluginID] = "inactive"
	}
}

// RememberNativeLoadStatus 记录原生适配器启停结果，供 /plugins/installed 立即反映
func (h *Host) RememberNativeLoadStatus(pluginID, status string) {
	h.rememberNativeLoadStatus(pluginID, status)
}

func (h *Host) rememberNativeLoadStatus(pluginID, status string) {
	if h == nil {
		return
	}
	pluginID = strings.TrimSpace(pluginID)
	status = strings.TrimSpace(status)
	if pluginID == "" || status == "" {
		return
	}
	h.mu.Lock()
	if h.runtimeLoadStatuses == nil {
		h.runtimeLoadStatuses = make(map[string]string)
	}
	h.runtimeLoadStatuses[pluginID] = status
	h.mu.Unlock()
	h.notifyStatusChanges()
}

// MarkPluginRuntimeStatus 记录运行期插件状态（gRPC Bridge 断线与状态上报）。
func (h *Host) MarkPluginRuntimeStatus(pluginID, status, reason string) {
	if h == nil {
		return
	}
	pluginID = strings.TrimSpace(pluginID)
	status = strings.TrimSpace(status)
	if pluginID == "" || status == "" {
		return
	}
	h.mu.Lock()
	if h.runtimeLoadStatuses == nil {
		h.runtimeLoadStatuses = make(map[string]string)
	}
	h.runtimeLoadStatuses[pluginID] = status
	if status == "failed" && strings.TrimSpace(reason) != "" {
		if h.goPluginLoadFailures == nil {
			h.goPluginLoadFailures = make(map[string]string)
		}
		h.goPluginLoadFailures[pluginID] = reason
	} else {
		delete(h.goPluginLoadFailures, pluginID)
	}
	h.mu.Unlock()
	h.notifyStatusChanges()
}

// PluginLoadFailureReasons 返回装载失败原因
func (h *Host) PluginLoadFailureReasons() map[string]string {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]string, len(h.plugins))
	for pluginID, rec := range h.plugins {
		if rec.ConfigError != "" {
			out[pluginID] = rec.ConfigError
		}
	}
	for pluginID, reason := range h.goPluginLoadFailures {
		out[pluginID] = reason
	}
	// 去掉「已由进程内 Go 适配器承接」等阻断文案，避免前端当成加载失败
	for pluginID := range h.nativeInProcessReasons {
		if rec, ok := h.plugins[pluginID]; ok && strings.TrimSpace(rec.ConfigError) != "" {
			continue
		}
		if status, ok := h.runtimeLoadStatuses[pluginID]; ok && status == "failed" {
			continue
		}
		delete(out, pluginID)
	}
	return out
}

// StartupLoadStatus 返回尚未注册插件在启动阶段的加载状态。
// gRPC Bridge 与 go_native 的装载结果会直接写入注册表，未注册的插件视为未加载。
func (h *Host) StartupLoadStatus() string {
	return "not_loaded"
}

// StartupLoadReason 返回启动阶段等待或失败的具体原因。
func (h *Host) StartupLoadReason() string {
	return ""
}
