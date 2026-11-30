package host

import (
	"context"
	"strings"

	"MaiGo/internal/plugin_runtime/capabilities"
	"MaiGo/internal/plugin_runtime/protocol"
	chinesetypo "MaiGo/plugins/built_in/chinese_typo"
)

// DeclaredRPCError 携带 RPC 错误码的注册/能力调用错误。
//
// gRPC Bridge 用它把 Host 公共入口的失败还原成协议信封。
type DeclaredRPCError struct {
	Code    protocol.ErrorCode
	Message string
	Details map[string]any
}

func (e *DeclaredRPCError) Error() string { return e.Message }

// RegisterPluginDeclaration 注册插件声明，对齐 plugin.register_plugin 的校验与落地顺序。
//
// 传输无关：gRPC Bridge 与 go_native 都走这里，再各自封装响应。
func (h *Host) RegisterPluginDeclaration(ctx context.Context, group RunnerGroup, reg protocol.RegisterPluginPayload) (map[string]any, error) {
	pluginID := strings.TrimSpace(reg.PluginID)
	if pluginID == "" {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: "plugin_id 不能为空"}
	}
	if pluginID == chinesetypo.PluginID {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeMethodNotAllowed, Message: "麦麦小工具由进程内 Go 插件管理"}
	}
	if h.ManagesGoPlugin(pluginID) {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeMethodNotAllowed, Message: "插件由 Go 宿主管理"}
	}
	buttons, err := NormalizeDesktopPetButtons(reg.DesktopPetButtons, reg.ConfigError)
	if err != nil {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: err.Error(), Details: map[string]any{"plugin_id": pluginID}}
	}
	rec := PluginRecord{
		PluginID:                  pluginID,
		DisplayName:               reg.DisplayName,
		PluginVersion:             reg.PluginVersion,
		PluginType:                reg.PluginType,
		RunnerGroup:               group,
		ConfigError:               reg.ConfigError,
		DefaultConfig:             reg.DefaultConfig,
		ConfigSchema:              reg.ConfigSchema,
		Capabilities:              reg.CapabilitiesRequired,
		ConfigReloadSubscriptions: reg.ConfigReloadSubscriptions,
		LLMProviders:              reg.LLMProviders,
		DesktopPetButtons:         buttons,
	}
	if registry := h.LLMProviderRegistry(); registry != nil {
		if err := registry.ValidatePluginProviders(pluginID, reg.LLMProviders); err != nil {
			return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: err.Error(), Details: map[string]any{
				"plugin_id":          pluginID,
				"llm_provider_count": len(reg.LLMProviders),
			}}
		}
	}
	// 先做无副作用的 WebUI 校验，再落地组件订阅；任一环节不合法则整体失败
	if _, err := ValidateWebUIExtension(reg.WebUI); err != nil {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: err.Error(), Details: map[string]any{"plugin_id": pluginID}}
	}
	// 对齐 Python supervisor.py:1215-1226：WebUI 只能绑定本次注册中明确存在的静态 API
	if err := ValidateWebUIAPIBindings(reg.Components, reg.WebUI); err != nil {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: err.Error(), Details: map[string]any{"plugin_id": pluginID}}
	}
	hookHandlers, err := h.ApplyPluginComponents(rec, reg.Components)
	if err != nil {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: err.Error(), Details: map[string]any{
			"plugin_id":       pluginID,
			"component_count": len(reg.Components),
		}}
	}
	if err := h.ApplyWebUIExtension(pluginID, reg.WebUI); err != nil {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: err.Error(), Details: map[string]any{"plugin_id": pluginID}}
	}
	if err := h.UnregisterPluginGatewayDrivers(ctx, pluginID); err != nil {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: err.Error(), Details: map[string]any{"plugin_id": pluginID}}
	}
	h.RegisterPlugin(rec)
	registeredAPIs := 0
	if registry := h.APIRegistry(); registry != nil {
		registeredAPIs = registry.CountByPlugin(pluginID)
	}
	llmProviders := 0
	if registry := h.LLMProviderRegistry(); registry != nil {
		llmProviders = registry.CountPlugin(pluginID)
	}
	return map[string]any{
		"accepted":                 true,
		"plugin_id":                pluginID,
		"registered_components":    countRuntimeComponents(reg.Components),
		"registered_apis":          registeredAPIs,
		"message_gateways":         h.MessageGatewayCount(pluginID),
		"llm_providers":            llmProviders,
		"registered_hook_handlers": hookHandlers,
	}, nil
}

func countRuntimeComponents(components []protocol.ComponentDeclaration) int {
	count := 0
	for _, component := range components {
		if !IsAPIComponent(component.ComponentType) {
			count++
		}
	}
	return count
}

// UnregisterPluginDeclaration 注销插件并返回清理统计，对齐 plugin.unregister。
func (h *Host) UnregisterPluginDeclaration(pluginID, reason string) (map[string]any, error) {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: "plugin_id 不能为空"}
	}
	if pluginID == chinesetypo.PluginID {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeMethodNotAllowed, Message: "麦麦小工具由进程内 Go 插件管理"}
	}
	if h.goPluginInstance(pluginID) != nil {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeMethodNotAllowed, Message: "插件由 Go 宿主管理"}
	}
	removedAPIs := 0
	if registry := h.APIRegistry(); registry != nil {
		removedAPIs = registry.CountByPlugin(pluginID)
	}
	removedProviders := 0
	if registry := h.LLMProviderRegistry(); registry != nil {
		removedProviders = registry.CountPlugin(pluginID)
	}
	removedComponents, removedRegistration := h.UnregisterPlugin(pluginID)
	return map[string]any{
		"accepted":              true,
		"plugin_id":             pluginID,
		"reason":                reason,
		"removed_components":    removedComponents,
		"removed_apis":          removedAPIs,
		"removed_llm_providers": removedProviders,
		"removed_registration":  removedRegistration,
	}, nil
}

// ExecuteCapabilityCall 校验授权并执行宿主能力，对齐 cap.call。
//
// 授权拒绝返回 DeclaredRPCError（E_CAPABILITY_DENIED）；能力自身失败原样返回。
func (h *Host) ExecuteCapabilityCall(ctx context.Context, pluginID, capability string, args map[string]any) (any, error) {
	capability = strings.TrimSpace(capability)
	if capability == "" {
		return nil, &DeclaredRPCError{Code: protocol.ErrorCodeBadPayload, Message: "能力调用 payload 非法"}
	}
	if args == nil {
		args = map[string]any{}
	}
	if !capabilities.IsAlwaysAllowed(capability) {
		allowed, reason := h.Authorization().Check(pluginID, capability)
		if !allowed {
			return nil, &DeclaredRPCError{Code: protocol.ErrorCodeCapabilityDenied, Message: reason, Details: map[string]any{
				"plugin_id":  pluginID,
				"capability": capability,
			}}
		}
	}
	return h.InvokeCapability(ctx, pluginID, capability, args)
}
