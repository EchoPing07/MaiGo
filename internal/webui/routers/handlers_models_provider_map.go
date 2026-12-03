package webuiapi

import (
	maibotcfg "MaiGo/internal/config/maibot"
)

func catalogAPIProviderFromMap(raw map[string]any) maibotcfg.APIProvider {
	provider := maibotcfg.APIProvider{
		Name:                  mapString(raw, "name"),
		BaseUrl:               mapString(raw, "base_url"),
		ApiKey:                mapString(raw, "api_key"),
		ClientType:            defaultString(mapString(raw, "client_type"), "openai"),
		AuthType:              mapString(raw, "auth_type"),
		AuthHeaderName:        mapString(raw, "auth_header_name"),
		AuthHeaderPrefix:      mapString(raw, "auth_header_prefix"),
		AuthQueryName:         mapString(raw, "auth_query_name"),
		DefaultHeaders:        stringMapFromAny(raw["default_headers"]),
		DefaultQuery:          stringMapFromAny(raw["default_query"]),
		Organization:          raw["organization"],
		Project:               raw["project"],
		ModelListEndpoint:     mapString(raw, "model_list_endpoint"),
		ReasoningParseMode:    mapString(raw, "reasoning_parse_mode"),
		ToolArgumentParseMode: mapString(raw, "tool_argument_parse_mode"),
	}
	if _, ok := raw["auth_header_prefix"]; ok {
		provider.AuthHeaderPrefixSet = true
	}
	return provider
}

func mapString(raw map[string]any, key string) string {
	if value, ok := raw[key].(string); ok {
		return value
	}
	return ""
}
