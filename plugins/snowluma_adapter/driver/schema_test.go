package snowluma

import (
	"encoding/json"
	"testing"
)

func TestConfigSchemaMapCarriesInternationalMetadata(t *testing.T) {
	schema := ConfigSchemaMap()
	sections := schema["sections"].(map[string]any)
	field := func(section, name string) map[string]any {
		return sections[section].(map[string]any)["fields"].(map[string]any)[name].(map[string]any)
	}

	token := field("client", "token")
	if token["label"] != "访问令牌" || token["input_type"] != "password" {
		t.Fatalf("token field = %#v", token)
	}
	i18n, ok := token["i18n"].(map[string]any)
	if !ok {
		t.Fatalf("token field lost i18n metadata: %#v", token)
	}
	for _, lang := range []string{"en_US", "ja_JP"} {
		entry, ok := i18n[lang].(map[string]any)
		if !ok || asString(entry["label"]) == "" {
			t.Fatalf("token i18n %s = %#v", lang, i18n[lang])
		}
	}
	if field("notice", "enable_group_ban")["i18n"] == nil {
		t.Fatal("notice field lost i18n metadata")
	}
	if version := schema["plugin_info"].(map[string]any)["version"]; version != "1.3.3" {
		t.Fatalf("plugin version = %#v", version)
	}
}

func TestParseSettingsDeduplicatesFilterLists(t *testing.T) {
	settings, err := ParseSettings(map[string]any{"filters": map[string]any{
		"ban_user_id":           []any{"123", "123", " 456 ", int64(789)},
		"regex_filter_patterns": []any{"^a", "^a", "b"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.Filters.BanUserID) != 3 || len(settings.Filters.RegexFilterPatterns) != 2 {
		t.Fatalf("filters = %#v", settings.Filters)
	}
}

func TestParseSettingsValidatesStrictPydanticTypesAndLegacyMigration(t *testing.T) {
	// 合法默认缺省值与历史迁移应正常通过
	migrated, err := ParseSettings(map[string]any{
		"plugin": map[string]any{
			"config_version":   "2.7.1",
			"enabled":          "true",
			"enable_poke_tool": int64(1),
		},
		"luma_client": map[string]any{
			"host":         "192.0.2.10",
			"port":         "3456",
			"access_token": "tok",
		},
		"client": map[string]any{
			"client_type": "NapCat",
			"server":      "127.0.0.1",
		},
		"filters": map[string]any{
			"ignore_self_message": "false",
			"ban_user_id":         []any{"00123", 456},
		},
	})
	if err != nil {
		t.Fatalf("valid migrated config failed: %v", err)
	}
	if !migrated.Plugin.Enabled || migrated.Plugin.ConfigVersion != SupportedConfigVersion ||
		!migrated.ChatAbilities.EnablePokeTool || migrated.Debug.IgnoreSelfMessage ||
		migrated.Client.ClientType != "napcat" || migrated.Client.Server != "127.0.0.1" ||
		migrated.Client.Port != 3456 || migrated.Client.Token != "tok" ||
		len(migrated.Filters.BanUserID) != 2 || migrated.Filters.BanUserID[0] != "123" {
		t.Fatalf("unexpected migrated settings: %+v", migrated)
	}

	// 反例：非法布尔/整数/浮点数/枚举/越界/列表项类型均须报错，不得静默回退
	invalidCases := []struct {
		name string
		raw  map[string]any
	}{
		{"non_map_section", map[string]any{"plugin": "bad"}},
		{"invalid_bool_string", map[string]any{"plugin": map[string]any{"enabled": "enabled"}}},
		{"invalid_bool_int", map[string]any{"notice": map[string]any{"enable_poke": 2}}},
		{"invalid_bool_chat_ability", map[string]any{"chat_abilities": map[string]any{"enable_mute_tool": "maybe"}}},
		{"invalid_bool_debug", map[string]any{"debug": map[string]any{"ignore_self_message": "disabled"}}},
		{"invalid_face_mode", map[string]any{"plugin": map[string]any{"qq_face_parse_mode": "unknown"}}},
		{"invalid_client_type", map[string]any{"client": map[string]any{"client_type": "lagrange"}}},
		{"invalid_regex_mode", map[string]any{"filters": map[string]any{"regex_filter_mode": "allowlist"}}},
		{"fractional_port", map[string]any{"client": map[string]any{"port": 3001.5}}},
		{"bool_port", map[string]any{"client": map[string]any{"port": true}}},
		{"port_zero", map[string]any{"client": map[string]any{"port": 0}}},
		{"port_overflow", map[string]any{"client": map[string]any{"port": 65536}}},
		{"non_numeric_port", map[string]any{"client": map[string]any{"port": "abc"}}},
		{"non_positive_heartbeat", map[string]any{"client": map[string]any{"heartbeat_interval": 0}}},
		{"negative_reconnect", map[string]any{"client": map[string]any{"reconnect_delay_sec": -1.5}}},
		{"invalid_timeout", map[string]any{"client": map[string]any{"action_timeout_sec": "nan"}}},
		{"non_string_server", map[string]any{"client": map[string]any{"server": 123}}},
		{"non_list_ban_user_id", map[string]any{"filters": map[string]any{"ban_user_id": "123"}}},
		{"non_numeric_ban_user_id", map[string]any{"filters": map[string]any{"ban_user_id": []any{"abc"}}}},
		{"zero_ban_user_id", map[string]any{"filters": map[string]any{"ban_user_id": []any{0}}}},
		{"bool_ban_user_id", map[string]any{"filters": map[string]any{"ban_user_id": []any{true}}}},
		{"non_string_pattern", map[string]any{"filters": map[string]any{"regex_filter_patterns": []any{123}}}},
		{"non_list_admin_users", map[string]any{"mute": map[string]any{"admin_users": "123"}}},
		{"non_positive_min_duration", map[string]any{"mute": map[string]any{"min_duration": 0}}},
		{"fractional_max_duration", map[string]any{"mute": map[string]any{"max_duration": json.Number("10.5")}}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseSettings(tc.raw); err == nil {
				t.Fatalf("case %s should have returned validation error", tc.name)
			}
		})
	}
}
