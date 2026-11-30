package grpcbridge

import (
	"go.uber.org/zap"
)

// cleanupSession 在 Bridge 断线或正常关停时清理该会话登记的全部插件。
//
// 异常断线置 failed 并记录原因；正常关停置 inactive。
func (s *Server) cleanupSession(session *bridgeSession, normal bool, reason string) {
	pluginIDs := session.pluginIDs()
	if len(pluginIDs) == 0 {
		return
	}
	status := "failed"
	if normal {
		status = "inactive"
	}
	if reason == "" {
		reason = "Bridge 连接已断开"
	}
	for _, pluginID := range pluginIDs {
		session.removePlugin(pluginID)
		if _, err := s.runtimeHost.UnregisterPluginDeclaration(pluginID, reason); err != nil {
			zap.L().Warn("Bridge 插件注销失败，回退为直接清理",
				zap.String("plugin_id", pluginID), zap.Error(err))
			s.runtimeHost.UnregisterPlugin(pluginID)
		}
		_ = s.runtimeHost.ApplyWebUIExtension(pluginID, nil)
		s.runtimeHost.MarkPluginRuntimeStatus(pluginID, status, reason)
	}
}
