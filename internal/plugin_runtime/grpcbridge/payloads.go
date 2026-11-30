package grpcbridge

import (
	"MaiGo/internal/plugin_runtime/protocol"
)

// decodeRegisterPlugin 解析 plugin.register 的 registration_json，保留嵌套动态负载的整数精度。
func decodeRegisterPlugin(raw []byte) (protocol.RegisterPluginPayload, error) {
	object, err := decodeJSONObject(raw)
	if err != nil {
		return protocol.RegisterPluginPayload{}, err
	}
	out := protocol.RegisterPluginPayload{
		PluginID:                  textField(object, "plugin_id"),
		DisplayName:               textField(object, "display_name"),
		PluginVersion:             textField(object, "plugin_version"),
		PluginType:                textField(object, "plugin_type"),
		CapabilitiesRequired:      stringSliceField(object, "capabilities_required"),
		Dependencies:              stringSliceField(object, "dependencies"),
		ConfigReloadSubscriptions: stringSliceField(object, "config_reload_subscriptions"),
		DefaultConfig:             mapField(object, "default_config"),
		ConfigSchema:              mapField(object, "config_schema"),
		ConfigError:               textField(object, "config_error"),
		WebUI:                     mapField(object, "webui"),
	}
	for _, item := range objectSliceField(object, "components") {
		out.Components = append(out.Components, protocol.ComponentDeclaration{
			Name:           textField(item, "name"),
			ComponentType:  textField(item, "component_type"),
			PluginID:       textField(item, "plugin_id"),
			ChatScope:      textField(item, "chat_scope"),
			Platforms:      stringSliceField(item, "platforms"),
			AllowedSession: stringSliceField(item, "allowed_session"),
			Metadata:       mapField(item, "metadata"),
		})
	}
	for _, item := range objectSliceField(object, "llm_providers") {
		out.LLMProviders = append(out.LLMProviders, protocol.LLMProviderDeclaration{
			ClientType:  textField(item, "client_type"),
			Name:        textField(item, "name"),
			Description: textField(item, "description"),
			Version:     textField(item, "version"),
			Metadata:    mapField(item, "metadata"),
			Formats:     mapField(item, "formats"),
		})
	}
	for _, item := range objectSliceField(object, "desktop_pet_buttons") {
		out.DesktopPetButtons = append(out.DesktopPetButtons, protocol.DesktopPetButton{
			ID:    textField(item, "id"),
			Label: textField(item, "label"),
			Icon:  textField(item, "icon"),
			Order: intField(item, "order"),
		})
	}
	return out, nil
}

// decodeRouteMessage 解析 host.route_message 的 JSON 负载。
func decodeRouteMessage(raw []byte) (protocol.RouteMessagePayload, error) {
	object, err := decodeJSONObject(raw)
	if err != nil {
		return protocol.RouteMessagePayload{}, err
	}
	return protocol.RouteMessagePayload{
		GatewayName:       textField(object, "gateway_name"),
		Message:           mapField(object, "message"),
		RouteMetadata:     mapField(object, "route_metadata"),
		ExternalMessageID: textField(object, "external_message_id"),
		DedupeKey:         textField(object, "dedupe_key"),
	}, nil
}

// decodeGatewayStateUpdate 解析 host.update_message_gateway_state 的 JSON 负载。
func decodeGatewayStateUpdate(raw []byte) (protocol.MessageGatewayStateUpdatePayload, error) {
	object, err := decodeJSONObject(raw)
	if err != nil {
		return protocol.MessageGatewayStateUpdatePayload{}, err
	}
	return protocol.MessageGatewayStateUpdatePayload{
		GatewayName: textField(object, "gateway_name"),
		Ready:       boolField(object, "ready"),
		Platform:    textField(object, "platform"),
		AccountID:   textField(object, "account_id"),
		Scope:       textField(object, "scope"),
		Metadata:    mapField(object, "metadata"),
	}, nil
}

// decodeLogEntries 解析 bridge.log_batch 的 entries_json。
func decodeLogEntries(raw []byte) ([]protocol.RunnerLogEntry, error) {
	value, err := decodeJSONValue(raw)
	if err != nil {
		return nil, err
	}
	items, ok := value.([]any)
	if !ok {
		return nil, nil
	}
	out := make([]protocol.RunnerLogEntry, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		logColor := textField(entry, "log_color_in_hex")
		var colorPtr *string
		if logColor != "" {
			colorPtr = &logColor
		}
		out = append(out, protocol.RunnerLogEntry{
			TimestampMS:   int64Field(entry, "timestamp_ms"),
			Level:         intField(entry, "level"),
			LoggerName:    textField(entry, "logger_name"),
			Message:       textField(entry, "message"),
			ExceptionText: textField(entry, "exception_text"),
			LogColorInHex: colorPtr,
		})
	}
	return out, nil
}

func int64Field(object map[string]any, key string) int64 {
	switch value := object[key].(type) {
	case int64:
		return value
	case int:
		return int64(value)
	case float64:
		return int64(value)
	default:
		return 0
	}
}
