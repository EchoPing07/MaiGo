package grpcbridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"MaiGo/internal/plugin_runtime/protocol"
)

// EnsureStarted 在托管模式下按需拉起 python_bridge；远程模式等待外部连接。
func (s *Server) EnsureStarted(ctx context.Context) error {
	if s == nil || !s.cfg.Enabled() {
		return errors.New("gRPC Bridge 未启用")
	}
	if !s.runtimeHost.HasEnabledPythonBridgePlugins() {
		return errors.New("没有启用中的 Python 插件")
	}
	if s.cfg.Mode == ModeManaged {
		if s.managed == nil {
			return errors.New("python_bridge 托管未初始化")
		}
		return s.managed.ensure(ctx)
	}
	return s.waitForSession(ctx)
}

// EnsurePlugin 启动 Bridge 并确保指定插件完成注册。
func (s *Server) EnsurePlugin(ctx context.Context, pluginID string) error {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return errors.New("plugin_id 不能为空")
	}
	if s.sessionFor(pluginID) != nil {
		return nil
	}
	if err := s.EnsureStarted(ctx); err != nil {
		return err
	}
	session := s.primarySession()
	if session == nil {
		return errors.New("没有可用的 python_bridge 连接")
	}
	if session.ownsPlugin(pluginID) {
		return nil
	}
	timeoutMS := int64(s.cfg.SpawnTimeout / time.Millisecond)
	if timeoutMS <= 0 {
		timeoutMS = 60000
	}
	resp, err := session.sendRequest(ctx, protocol.MethodPluginReload, pluginID, map[string]any{
		"plugin_id":                  pluginID,
		"reason":                     "config_enabled",
		"external_available_plugins": map[string]any{},
	}, timeoutMS)
	if err != nil {
		return fmt.Errorf("通知 python_bridge 加载插件失败: %w", err)
	}
	if resp.Error != nil {
		message, _ := resp.Error["message"].(string)
		if strings.TrimSpace(message) == "" {
			message = "python_bridge 拒绝加载插件"
		}
		return errors.New(message)
	}
	if pluginListed(resp.Payload, "inactive_plugins", pluginID) || pluginListed(resp.Payload, "explicitly_disabled_plugins", pluginID) {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, s.cfg.SpawnTimeout)
	defer cancel()
	if err := s.waitUntilHandled(waitCtx, pluginID); err != nil {
		return fmt.Errorf("等待插件 %s 注册超时: %w", pluginID, err)
	}
	return nil
}

// StopIfIdle 在全部 Python 插件禁用后关闭本地托管子进程。
func (s *Server) StopIfIdle(_ context.Context) error {
	if s == nil || s.managed == nil {
		return nil
	}
	s.managed.StopIfIdle()
	return nil
}

func (s *Server) waitForSession(ctx context.Context) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.primarySession() != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Server) waitUntilHandled(ctx context.Context, pluginID string) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.sessionFor(pluginID) != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// ManagedRunning 报告托管子进程是否存活。
func (s *Server) ManagedRunning() bool {
	if s == nil || s.managed == nil {
		return false
	}
	return s.managed.processID() != 0
}

// ManagedPID 返回托管子进程 PID；未运行时为 0。
func (s *Server) ManagedPID() int {
	if s == nil || s.managed == nil {
		return 0
	}
	return s.managed.processID()
}

// HasSessions 报告是否存在已握手的 Bridge 连接。
func (s *Server) HasSessions() bool {
	return s != nil && s.primarySession() != nil
}

func (s *Server) primarySession() *bridgeSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for session := range s.sessions {
		if session.isReady() {
			return session
		}
	}
	return nil
}

func pluginListed(payload map[string]any, key, pluginID string) bool {
	items, ok := payload[key].([]any)
	if !ok {
		if list, ok := payload[key].([]string); ok {
			for _, item := range list {
				if item == pluginID {
					return true
				}
			}
		}
		return false
	}
	for _, item := range items {
		if text, ok := item.(string); ok && text == pluginID {
			return true
		}
	}
	return false
}
