package host

import "strings"

// SetForcePluginCompatibility 设置强制插件兼容开关
func (h *Host) SetForcePluginCompatibility(enabled bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.forcePluginCompatibility = enabled
	h.mu.Unlock()
}

// ForcePluginCompatibility 返回强制插件兼容开关
func (h *Host) ForcePluginCompatibility() bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.forcePluginCompatibility
}

func parseForcePluginCompatibilityEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
