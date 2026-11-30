package host

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"go.uber.org/zap"

	"MaiGo/internal/platform_io"
	chinesetypo "MaiGo/plugins/built_in/chinese_typo"
)

// ApplyPluginConfig 串行应用插件配置到运行时，WebUI 与手工文件变更共用同一入口
// 对齐 Python integration.py:257-330 apply_plugin_config
// 返回 runtime_status：success / inactive / config_error / stopped
func (h *Host) ApplyPluginConfig(ctx context.Context, pluginID string) (string, error) {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return "", errors.New("plugin_id 不能为空")
	}
	if h == nil {
		return "stopped", nil
	}
	defer h.reconcilePythonBridge(ctx)
	if pluginID == chinesetypo.PluginID {
		return h.applyBuiltinTypo()
	}
	if IsNativeAdapter(pluginID) {
		return h.applyNativePluginConfig(ctx, pluginID)
	}
	if h.ManagesGoPlugin(pluginID) {
		status, err := h.applyGoPlugin(ctx, pluginID, false)
		h.rememberGoPluginStatus(pluginID, status, err)
		return status, err
	}
	if h.pluginBackendFor(pluginID) != nil {
		return h.applyBackendPluginConfig(ctx, pluginID)
	}
	if h.IsPythonBridgePlugin(pluginID) && h.IsEnabledPythonBridgePlugin(pluginID) {
		if controller := h.PythonBridgeController(); controller != nil {
			if err := controller.EnsurePlugin(ctx, pluginID); err != nil {
				return "", fmt.Errorf("Python 插件运行时启动失败: %w", err)
			}
			if h.pluginBackendFor(pluginID) != nil {
				return h.applyBackendPluginConfig(ctx, pluginID)
			}
		}
	}
	return "stopped", nil
}

// applyBackendPluginConfig 应用由 gRPC Bridge 承接的插件配置。
func (h *Host) applyBackendPluginConfig(ctx context.Context, pluginID string) (string, error) {
	h.pluginFileUpdateMu.Lock()
	defer h.pluginFileUpdateMu.Unlock()
	snapshot, err := h.InspectPluginConfig(ctx, pluginID, nil, false)
	if err != nil {
		return "", err
	}
	if snapshot.ConfigError != "" {
		h.forgetAppliedConfig(pluginID)
		return "config_error", nil
	}
	registered := h.HasPluginBackend(pluginID)
	if h.appliedConfigMatches(pluginID, snapshot.NormalizedConfig) && registered == snapshot.Enabled {
		if registered {
			return "success", nil
		}
		return "inactive", nil
	}
	h.setPluginTransition(pluginID, snapshot.Enabled)
	defer h.clearPluginTransition(pluginID)
	if !snapshot.Enabled {
		if registered {
			if _, reloadErr := h.ReloadPlugin(ctx, pluginID, "config_disabled", nil); reloadErr != nil {
				return "", fmt.Errorf("插件卸载失败: %w", reloadErr)
			}
		}
		h.rememberAppliedConfig(pluginID, snapshot.NormalizedConfig)
		return "inactive", nil
	}
	if registered {
		acknowledged, notifyErr := h.NotifyPluginConfigUpdated(ctx, pluginID, snapshot.NormalizedConfig, "", "self")
		if notifyErr != nil {
			return "", fmt.Errorf("插件配置更新通知失败: %w", notifyErr)
		}
		if !acknowledged {
			return "", errors.New("插件配置更新通知失败")
		}
		h.rememberAppliedConfig(pluginID, snapshot.NormalizedConfig)
		return "success", nil
	}
	if _, loadErr := h.ReloadPlugin(ctx, pluginID, "config_enabled", nil); loadErr != nil {
		return "", fmt.Errorf("插件未能激活，请检查依赖插件及运行日志: %w", loadErr)
	}
	h.rememberAppliedConfig(pluginID, snapshot.NormalizedConfig)
	return "success", nil
}

func (h *Host) applyNativePluginConfig(ctx context.Context, pluginID string) (string, error) {
	h.pluginFileUpdateMu.Lock()
	defer h.pluginFileUpdateMu.Unlock()
	if repaired, repairErr := h.RepairVersionlessPluginConfig(ctx, pluginID); repairErr != nil {
		zap.L().Warn("原生插件配置自动修复失败", zap.String("plugin_id", pluginID), zap.Error(repairErr))
	} else if repaired {
		zap.L().Info("原生插件配置已重建", zap.String("plugin_id", pluginID))
	}
	snapshot, err := h.InspectPluginConfig(ctx, pluginID, nil, false)
	if err != nil {
		return "", err
	}
	if snapshot.ConfigError != "" {
		h.forgetAppliedConfig(pluginID)
		return "config_error", nil
	}
	started := platformio.DefaultNativeRuntime().IsStarted(pluginID)
	if h.appliedConfigMatches(pluginID, snapshot.NormalizedConfig) && started == snapshot.Enabled {
		if started {
			h.rememberNativeLoadStatus(pluginID, "success")
			return "success", nil
		}
		h.rememberNativeLoadStatus(pluginID, "inactive")
		return "inactive", nil
	}
	h.setPluginTransition(pluginID, snapshot.Enabled)
	defer h.clearPluginTransition(pluginID)
	if !snapshot.Enabled {
		if started {
			if err := h.NativeTeardown(ctx, pluginID); err != nil {
				return "", fmt.Errorf("原生适配器卸载失败: %w", err)
			}
			h.SyncPluginDependencies(ctx, h.PluginDirs(), nil)
		}
		h.rememberAppliedConfig(pluginID, snapshot.NormalizedConfig)
		h.rememberNativeLoadStatus(pluginID, "inactive")
		return "inactive", nil
	}
	if started {
		if err := h.NativeTeardown(ctx, pluginID); err != nil {
			return "", fmt.Errorf("原生适配器重启前卸载失败: %w", err)
		}
	}
	if err := h.StartNativeRuntimeIfEnabled(ctx, pluginID); err != nil {
		h.rememberNativeLoadStatus(pluginID, "failed")
		return "", fmt.Errorf("原生适配器启动失败: %w", err)
	}
	h.SetNativeInProcessReason(pluginID, "已由进程内 Go 适配器承接")
	h.SyncPluginDependencies(ctx, h.PluginDirs(), nil)
	h.rememberAppliedConfig(pluginID, snapshot.NormalizedConfig)
	h.rememberNativeLoadStatus(pluginID, "success")
	return "success", nil
}

// appliedConfigMatches 判断配置是否与上次应用的一致
func (h *Host) appliedConfigMatches(pluginID string, config map[string]any) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	previous, ok := h.appliedPluginConfigs[pluginID]
	if !ok {
		return false
	}
	return configMapsEqual(previous, config)
}

// rememberAppliedConfig 记录已应用的配置快照
func (h *Host) rememberAppliedConfig(pluginID string, config map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.appliedPluginConfigs == nil {
		h.appliedPluginConfigs = map[string]map[string]any{}
	}
	h.appliedPluginConfigs[pluginID] = cloneConfigMap(config)
}

// forgetAppliedConfig 清除已应用配置，对齐 Python 的 pop(plugin_id, None)
func (h *Host) forgetAppliedConfig(pluginID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.appliedPluginConfigs, pluginID)
}

// setPluginTransition 记录插件过渡状态，对齐 Python _plugin_transitions
func (h *Host) setPluginTransition(pluginID string, enabled bool) {
	state := "stopping"
	if enabled {
		state = "loading"
	}
	h.mu.Lock()
	if h.pluginTransitions == nil {
		h.pluginTransitions = map[string]string{}
	}
	h.pluginTransitions[pluginID] = state
	h.mu.Unlock()
	h.notifyStatusChanges()
}

// clearPluginTransition 清除过渡状态
func (h *Host) clearPluginTransition(pluginID string) {
	h.mu.Lock()
	delete(h.pluginTransitions, pluginID)
	h.mu.Unlock()
	h.notifyStatusChanges()
}

// SetPluginTransitionForTest 供测试设置过渡状态
func (h *Host) SetPluginTransitionForTest(pluginID, state string) {
	h.mu.Lock()
	if h.pluginTransitions == nil {
		h.pluginTransitions = map[string]string{}
	}
	h.pluginTransitions[pluginID] = state
	h.mu.Unlock()
}

// PluginTransition 返回插件当前过渡状态，空串表示无过渡
func (h *Host) PluginTransition(pluginID string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.pluginTransitions[pluginID]
}

// cloneConfigMap 浅拷贝配置对象
func cloneConfigMap(config map[string]any) map[string]any {
	if config == nil {
		return nil
	}
	cloned := make(map[string]any, len(config))
	for key, value := range config {
		cloned[key] = value
	}
	return cloned
}

// configMapsEqual 比较两个配置对象是否等价
func configMapsEqual(left, right map[string]any) bool {
	if len(left) != len(right) {
		return false
	}
	for key, leftValue := range left {
		rightValue, ok := right[key]
		if !ok || !configValuesEqual(leftValue, rightValue) {
			return false
		}
	}
	return true
}

// configValuesEqual 递归比较配置值
func configValuesEqual(left, right any) bool {
	leftMap, leftIsMap := left.(map[string]any)
	rightMap, rightIsMap := right.(map[string]any)
	if leftIsMap || rightIsMap {
		if !leftIsMap || !rightIsMap {
			return false
		}
		return configMapsEqual(leftMap, rightMap)
	}
	leftList, leftIsList := left.([]any)
	rightList, rightIsList := right.([]any)
	if leftIsList || rightIsList {
		if !leftIsList || !rightIsList || len(leftList) != len(rightList) {
			return false
		}
		for index := range leftList {
			if !configValuesEqual(leftList[index], rightList[index]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(left, right)
}
