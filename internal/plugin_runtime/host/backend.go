package host

import (
	"context"
	"strings"

	"MaiGo/internal/plugin_runtime/protocol"
)

// PluginBackend 传输无关的插件后端。
//
// go_native 子进程与后续 gRPC python_bridge 都按 plugin_id 把 Host 的下行请求
// 实现为该接口；Host 只负责选择后端，不感知底层传输。
type PluginBackend interface {
	// Handles 报告该后端是否负责指定插件。
	Handles(pluginID string) bool
	// SendRequest 向插件投递一次请求并返回协议信封。
	SendRequest(ctx context.Context, method, pluginID string, payload map[string]any, timeoutMS int64) (protocol.Envelope, error)
}

// RegisterPluginBackend 注册一个插件后端，后注册者优先匹配。
func (h *Host) RegisterPluginBackend(backend PluginBackend) {
	if h == nil || backend == nil {
		return
	}
	h.pluginBackendsMu.Lock()
	h.pluginBackends = append(h.pluginBackends, backend)
	h.pluginBackendsMu.Unlock()
}

// PluginFileProxyResolver 报告插件运行实例是否通过字节代理访问宿主文件。
type PluginFileProxyResolver func(pluginID string) (supportsFileProxy, remote bool)

// SetPluginFileProxyResolver 注入文件代理能力查询，供 webui.claim_upload 远程透传使用。
func (h *Host) SetPluginFileProxyResolver(resolver PluginFileProxyResolver) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.fileProxyResolver = resolver
	h.mu.Unlock()
}

// PluginFileProxyEnabled 返回插件的文件代理与远程模式开关。
func (h *Host) PluginFileProxyEnabled(pluginID string) (supportsFileProxy, remote bool) {
	if h == nil {
		return false, false
	}
	h.mu.RLock()
	resolver := h.fileProxyResolver
	h.mu.RUnlock()
	if resolver == nil {
		return false, false
	}
	return resolver(strings.TrimSpace(pluginID))
}

// pluginBackendFor 返回负责该插件的后端。
func (h *Host) pluginBackendFor(pluginID string) PluginBackend {
	if h == nil {
		return nil
	}
	pluginID = strings.TrimSpace(pluginID)
	h.pluginBackendsMu.RLock()
	defer h.pluginBackendsMu.RUnlock()
	for index := len(h.pluginBackends) - 1; index >= 0; index-- {
		if backend := h.pluginBackends[index]; backend.Handles(pluginID) {
			return backend
		}
	}
	return nil
}
