package host

import (
	"context"
	"sort"
	"strings"

	"go.uber.org/zap"

	"MaiGo/internal/common/version"
)

// DependencySyncResult 依赖扫描的结果摘要。
type DependencySyncResult struct {
	BlockedPluginReasons map[string]string
}

// SyncPluginDependencies 汇总冲突、适配器迁移与进程内承接原因，并把阻止列表写回 Host。
// Python 包依赖由 python_bridge 负责安装，宿主只做 manifest 级冲突扫描。
func (h *Host) SyncPluginDependencies(
	ctx context.Context,
	pluginDirs []string,
	initialBlockedPluginReasons map[string]string,
) (DependencySyncResult, []string) {
	_ = ctx
	merged := mergeBlockedReasons(initialBlockedPluginReasons, h.conflictBlockedReasons(pluginDirs))
	merged = mergeBlockedReasons(merged, h.adapterMigrationReasons())
	merged = mergeBlockedReasons(merged, h.nativeInProcessReasonsSnapshot())
	previous := h.BlockedPluginReasons()
	h.SetBlockedPluginReasons(merged)
	changedSet := make(map[string]struct{})
	for pluginID, reason := range previous {
		if merged[pluginID] != reason {
			changedSet[pluginID] = struct{}{}
		}
	}
	for pluginID, reason := range merged {
		if previous[pluginID] != reason {
			changedSet[pluginID] = struct{}{}
		}
	}
	changed := make([]string, 0, len(changedSet))
	for pluginID := range changedSet {
		changed = append(changed, pluginID)
	}
	sort.Strings(changed)
	return DependencySyncResult{BlockedPluginReasons: merged}, changed
}

// conflictBlockedReasons 扫描重复插件 ID 与 LLM Provider client_type 冲突
// 对齐 Python integration.py:639-663：重复 ID 先记日志，冲突原因并入阻止列表
func (h *Host) conflictBlockedReasons(pluginDirs []string) map[string]string {
	if h.manifestConflicts == nil {
		// 未注入扫描器时不做冲突判定；插件按原有目录顺序加载
		return nil
	}
	reasons := h.manifestConflicts.ScanManifestConflicts(pluginDirs, version.String(), h.ForcePluginCompatibility())
	if len(reasons) > 0 {
		details := make([]string, 0, len(reasons))
		for pluginID, reason := range reasons {
			details = append(details, pluginID+": "+reason)
		}
		sort.Strings(details)
		zap.L().Error("检测到重复插件 ID，冲突插件将被隔离，其余插件继续加载",
			zap.String("details", strings.Join(details, "; ")))
	}
	return reasons
}

// mergeBlockedReasons 合并两组阻止原因，后者覆盖同键
func mergeBlockedReasons(base, extra map[string]string) map[string]string {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	merged := make(map[string]string, len(base)+len(extra))
	for pluginID, reason := range base {
		merged[pluginID] = reason
	}
	for pluginID, reason := range extra {
		merged[pluginID] = reason
	}
	return merged
}
