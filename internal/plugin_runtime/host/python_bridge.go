package host

import (
	"context"
	"errors"
	"strings"
)

// PythonBridgeController 由 gRPC Bridge 实现，供 Host 按需拉起并激活 Python 插件。
type PythonBridgeController interface {
	EnsureStarted(ctx context.Context) error
	EnsurePlugin(ctx context.Context, pluginID string) error
	StopIfIdle(ctx context.Context) error
}

// SetPythonBridgeController 注入 gRPC Bridge 控制器。
func (h *Host) SetPythonBridgeController(controller PythonBridgeController) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.pythonBridge = controller
	h.mu.Unlock()
}

// PythonBridgeController 返回当前 gRPC Bridge 控制器。
func (h *Host) PythonBridgeController() PythonBridgeController {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.pythonBridge
}

// EnsurePythonBridgeStarted 在存在启用中的 Python 插件时拉起托管 Bridge。
func (h *Host) EnsurePythonBridgeStarted(ctx context.Context) error {
	if h == nil || !h.HasEnabledPythonBridgePlugins() {
		return nil
	}
	controller := h.PythonBridgeController()
	if controller == nil {
		return errors.New("gRPC Bridge 未配置")
	}
	return controller.EnsureStarted(ctx)
}

// EnsurePythonBridgePlugin 按需启动 Bridge 并等待指定插件完成注册。
func (h *Host) EnsurePythonBridgePlugin(ctx context.Context, pluginID string) (bool, error) {
	pluginID = strings.TrimSpace(pluginID)
	if h == nil || !h.IsPythonBridgePlugin(pluginID) {
		return false, nil
	}
	controller := h.PythonBridgeController()
	if controller == nil {
		return false, errors.New("gRPC Bridge 未配置，Python 插件无法运行")
	}
	if err := controller.EnsurePlugin(ctx, pluginID); err != nil {
		return false, err
	}
	return h.pluginBackendFor(pluginID) != nil, nil
}

// reconcilePythonBridge 在全部 Python 插件禁用后关闭托管子进程。
func (h *Host) reconcilePythonBridge(ctx context.Context) {
	if h == nil || h.HasEnabledPythonBridgePlugins() {
		return
	}
	if controller := h.PythonBridgeController(); controller != nil {
		_ = controller.StopIfIdle(ctx)
	}
}
