package protocol

// 常用 RPC 载荷子集，完整模型见 MaiBot src/plugin_runtime/protocol/envelope.py

// HelloPayload runner.hello 握手请求
type HelloPayload struct {
	RunnerID     string `json:"runner_id"`
	SDKVersion   string `json:"sdk_version"`
	SessionToken string `json:"session_token"`
}

// HelloResponsePayload runner.hello 握手响应
type HelloResponsePayload struct {
	Accepted    bool   `json:"accepted"`
	HostVersion string `json:"host_version"`
	Reason      string `json:"reason"`
}

// CapabilityRequestPayload cap.* 请求（插件 → Host）
type CapabilityRequestPayload struct {
	Capability string         `json:"capability"`
	Args       map[string]any `json:"args"`
}

// CapabilityResponsePayload cap.* 响应
type CapabilityResponsePayload struct {
	Success bool `json:"success"`
	Result  any  `json:"result"`
}

// InvokePayload plugin.invoke.* 请求
type InvokePayload struct {
	ComponentName string         `json:"component_name"`
	Args          map[string]any `json:"args"`
}

// InvokeResultPayload plugin.invoke.* 响应
type InvokeResultPayload struct {
	Success bool `json:"success"`
	Result  any  `json:"result"`
}

// LLMProviderDeclaration 插件声明的 LLM Provider，对齐 protocol.envelope.LLMProviderDeclaration
type LLMProviderDeclaration struct {
	ClientType  string         `json:"client_type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Version     string         `json:"version"`
	Metadata    map[string]any `json:"metadata"`
	Formats     map[string]any `json:"formats"`
}

// BootstrapPluginPayload plugin.bootstrap 请求，对齐 protocol.envelope.BootstrapPluginPayload
type BootstrapPluginPayload struct {
	PluginID             string   `json:"plugin_id"`
	PluginVersion        string   `json:"plugin_version"`
	PluginType           string   `json:"plugin_type"`
	CapabilitiesRequired []string `json:"capabilities_required"`
}

// ComponentDeclaration 单个组件声明，对齐 protocol.envelope.ComponentDeclaration
type ComponentDeclaration struct {
	Name           string         `json:"name"`
	ComponentType  string         `json:"component_type"`
	PluginID       string         `json:"plugin_id"`
	ChatScope      string         `json:"chat_scope"`
	Platforms      []string       `json:"platforms"`
	AllowedSession []string       `json:"allowed_session"`
	Metadata       map[string]any `json:"metadata"`
}

// RegisterPluginPayload plugin.register_components / plugin.register_plugin
type RegisterPluginPayload struct {
	PluginID                  string                   `json:"plugin_id"`
	DisplayName               string                   `json:"display_name"`
	PluginVersion             string                   `json:"plugin_version"`
	PluginType                string                   `json:"plugin_type"`
	Components                []ComponentDeclaration   `json:"components"`
	LLMProviders              []LLMProviderDeclaration `json:"llm_providers"`
	CapabilitiesRequired      []string                 `json:"capabilities_required"`
	Dependencies              []string                 `json:"dependencies"`
	ConfigReloadSubscriptions []string                 `json:"config_reload_subscriptions"`
	DefaultConfig             map[string]any           `json:"default_config"`
	ConfigSchema              map[string]any           `json:"config_schema"`
	ConfigError               string                   `json:"config_error"`
	DesktopPetButtons         []DesktopPetButton       `json:"desktop_pet_buttons"`
	WebUI                     map[string]any           `json:"webui"`
}

// MessageGatewayStateUpdatePayload 消息网关运行时状态更新，对齐 protocol.envelope.MessageGatewayStateUpdatePayload
type MessageGatewayStateUpdatePayload struct {
	GatewayName string         `json:"gateway_name"`
	Ready       bool           `json:"ready"`
	Platform    string         `json:"platform"`
	AccountID   string         `json:"account_id"`
	Scope       string         `json:"scope"`
	Metadata    map[string]any `json:"metadata"`
}

// RouteMessagePayload 消息网关入站消息，对齐 protocol.envelope.RouteMessagePayload
type RouteMessagePayload struct {
	GatewayName       string         `json:"gateway_name"`
	Message           map[string]any `json:"message"`
	RouteMetadata     map[string]any `json:"route_metadata"`
	ExternalMessageID string         `json:"external_message_id"`
	DedupeKey         string         `json:"dedupe_key"`
}

// DesktopPetButton 桌宠按钮声明，对齐 plugin_runtime.desktop_pet_buttons.DesktopPetButton
type DesktopPetButton struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Icon  string `json:"icon"`
	Order int    `json:"order"`
}

// DesktopPetButtonState 单个按钮的运行态，对齐 DesktopPetButtonState
type DesktopPetButtonState struct {
	Visible  bool   `json:"visible"`
	Disabled bool   `json:"disabled"`
	Text     string `json:"text"`
}

// DesktopPetButtonSnapshot 桌宠按钮快照，对齐 DesktopPetButtonSnapshot
type DesktopPetButtonSnapshot struct {
	Buttons []DesktopPetButton               `json:"buttons"`
	States  map[string]DesktopPetButtonState `json:"states"`
}

// UnregisterPluginPayload plugin.unregister 请求，对齐 protocol.envelope.UnregisterPluginPayload
type UnregisterPluginPayload struct {
	PluginID string `json:"plugin_id"`
	Reason   string `json:"reason"`
}

// RunnerLogEntry Runner 日志条目，对齐 Python protocol.envelope.LogEntry
// 字段与 Python wire 完全一致：timestamp_ms/level 为整数，异常文本单独承载
type RunnerLogEntry struct {
	TimestampMS   int64   `json:"timestamp_ms"`
	Level         int     `json:"level"`
	LoggerName    string  `json:"logger_name"`
	Message       string  `json:"message"`
	ExceptionText string  `json:"exception_text"`
	LogColorInHex *string `json:"log_color_in_hex"`
}

// PluginGatewayInboundRequest 插件消息网关注入入站消息时的路由归属
type PluginGatewayInboundRequest struct {
	PluginID          string
	GatewayName       string
	DriverID          string
	Platform          string
	AccountID         string
	Scope             string
	ExternalMessageID string
	DedupeKey         string
	RouteMetadata     map[string]any
}
