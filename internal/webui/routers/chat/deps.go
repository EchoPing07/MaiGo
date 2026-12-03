// Package chat 提供 WebUI 的本地聊天路由（/api/chat 系列）。
//
// 对齐 MaiBot src/webui/routers/chat/。
package chat

import (
	"context"
	"net/http"

	auth "MaiGo/internal/webui/middleware"

	memory "MaiGo/internal/common/database"
	"MaiGo/internal/core/internal_chat"
	maisaruntime "MaiGo/internal/maisaka/runtime"
	"MaiGo/internal/platform_io"
)

// PlatformAdapterSource 提供平台适配器路由绑定与运行中驱动只读快照
type PlatformAdapterSource interface {
	AdapterRouteStatuses(routeKey platformio.RouteKey) []platformio.AdapterRouteStatus
	GetDriver(driverID string) platformio.Adapter
	AdapterDescriptors() []platformio.DriverDescriptor
}

// Deps 本地聊天路由依赖
type Deps struct {
	Memory           *memory.Manager
	Agent            *maisaruntime.Agent
	PlatformAdapters PlatformAdapterSource
	InstanceDir      string
	// ChatHub 内聊连接中心；用于 GET /api/chat/info 的 active_sessions
	ChatHub *internalchat.Hub

	// RequireAuth 认证校验；由父包注入
	RequireAuth func(w http.ResponseWriter, r *http.Request) bool
	// ValidateBody 请求体校验；由父包注入
	ValidateBody func(w http.ResponseWriter, r *http.Request) bool
	// AdapterPolicy 适配器策略管理器加载器，测试可注入；为空时走全局单例
	AdapterPolicy func() (*platformio.AdapterPolicyManager, error)
	// AdminAuth 认证管理器，供测试与中间件直接校验
	AdminAuth *auth.Manager
	// ReloadBotConfig 写入 bot_config 后热重载；为空则跳过（单测）
	ReloadBotConfig func() error
	// OnSessionDeleted 删除聊天流后清理运行期缓存；为空则仅走 Agent 侧
	OnSessionDeleted func(ctx context.Context, sessionID string)
	// OnClearHistory 清空历史前使心流短期上下文失效；对齐 heartflow_manager.clear_chat_history_context
	OnClearHistory func(ctx context.Context, sessionID string)
}
