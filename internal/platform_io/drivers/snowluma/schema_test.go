package snowluma

import "testing"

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
		"ban_user_id":           []any{"123", "123", " 456 "},
		"regex_filter_patterns": []any{"^a", "^a", "b"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.Filters.BanUserID) != 2 || len(settings.Filters.RegexFilterPatterns) != 2 {
		t.Fatalf("filters = %#v", settings.Filters)
	}
}
