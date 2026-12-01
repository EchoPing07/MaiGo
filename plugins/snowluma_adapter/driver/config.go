package snowluma

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"MaiGo/internal/platform_io"
	"MaiGo/internal/platform_io/drivers/onebot"
)

const (
	PluginID               = onebot.SnowLumaPluginID
	GatewayName            = "snowluma_gateway"
	DirectoryName          = "maibot-team_snowluma-adapter"
	SupportedConfigVersion = "2.8.0"
	DefaultClientHost      = "127.0.0.1"
	DefaultClientPort      = 3001
	DefaultReconnectSec    = 5.0
	DefaultHeartbeatSec    = 30.0
	DefaultActionTimeout   = 30.0
	PlatformQQ             = "qq"
	RouteTypeDuplex        = "duplex"
)

// PluginOptions 对齐 [plugin]
type PluginOptions struct {
	Enabled                  bool
	QQFaceParseMode          string
	EnableTextFaceConversion bool
	EnableTextAtConversion   bool
	ConfigVersion            string
}

// ChatAbilities 对齐 [chat_abilities]
type ChatAbilities struct {
	EnablePrivateChatTool bool
	EnablePokeTool        bool
	EnableRecallTool      bool
	EnableMuteTool        bool
	EnableEmojiLikeTool   bool
	EnableForwardTool     bool
}

// ClientConfig 对齐 [client]
type ClientConfig struct {
	ClientType        string
	Server            string
	Port              int
	Token             string
	HeartbeatInterval float64
	ReconnectDelaySec float64
	ActionTimeoutSec  float64
	ConnectionID      string
}

// NoticeConfig 对齐 [notice]
type NoticeConfig struct {
	Enabled                 bool
	EnablePoke              bool
	EnableFriendRecall      bool
	EnableGroupRecall       bool
	EnableGroupBan          bool
	EnableGroupMsgEmojiLike bool
	EnableGroupUpload       bool
	EnableGroupIncrease     bool
	EnableGroupDecrease     bool
	EnableGroupAdmin        bool
	EnableEssence           bool
	EnableGroupName         bool
}

// FiltersConfig 对齐 [filters]
type FiltersConfig struct {
	BanUserID              []string
	BanQQBot               bool
	RegexFilterEnabled     bool
	RegexFilterMode        string
	RegexFilterPatterns    []string
	RegexFilterShowDropped bool
}

// DebugConfig 对齐 [debug]
type DebugConfig struct {
	EnableAdaDebugRawMessageLog         bool
	EnableAdaDebugRawOutboundMessageLog bool
	IgnoreSelfMessage                   bool
}

// MuteConfig 对齐 [mute]
type MuteConfig struct {
	AdminUsers    []string
	AllowedGroups []string
	MinDuration   int
	MaxDuration   int
}

// Settings 完整配置
type Settings struct {
	Plugin        PluginOptions
	ChatAbilities ChatAbilities
	Client        ClientConfig
	Notice        NoticeConfig
	Filters       FiltersConfig
	Debug         DebugConfig
	Mute          MuteConfig
}

// DefaultSettings 返回对齐 2.8.0 的默认配置（plugin.enabled=false）
func DefaultSettings() Settings {
	return Settings{
		Plugin: PluginOptions{
			Enabled:         false,
			QQFaceParseMode: "description",
			ConfigVersion:   SupportedConfigVersion,
		},
		Client: ClientConfig{
			ClientType:        "auto",
			Server:            DefaultClientHost,
			Port:              DefaultClientPort,
			HeartbeatInterval: DefaultHeartbeatSec,
			ReconnectDelaySec: DefaultReconnectSec,
			ActionTimeoutSec:  DefaultActionTimeout,
		},
		Notice: NoticeConfig{
			Enabled:                 true,
			EnablePoke:              true,
			EnableFriendRecall:      true,
			EnableGroupRecall:       true,
			EnableGroupBan:          true,
			EnableGroupMsgEmojiLike: true,
			EnableGroupUpload:       true,
			EnableGroupIncrease:     true,
			EnableGroupDecrease:     true,
			EnableGroupAdmin:        true,
			EnableEssence:           true,
			EnableGroupName:         true,
		},
		Filters: FiltersConfig{
			BanUserID:           []string{},
			RegexFilterMode:     "blacklist",
			RegexFilterPatterns: []string{},
		},
		Mute: MuteConfig{
			AdminUsers:    []string{},
			AllowedGroups: []string{},
			MinDuration:   60,
			MaxDuration:   2592000,
		},
	}
}

// DefaultConfigMap 供 NativeRegistration.DefaultConfig
func DefaultConfigMap() map[string]any {
	return SettingsToMap(DefaultSettings())
}

// SettingsToMap 序列化为嵌套 map（落盘/Inspect）
func SettingsToMap(s Settings) map[string]any {
	return map[string]any{
		"plugin": map[string]any{
			"enabled":                     s.Plugin.Enabled,
			"qq_face_parse_mode":          s.Plugin.QQFaceParseMode,
			"enable_text_face_conversion": s.Plugin.EnableTextFaceConversion,
			"enable_text_at_conversion":   s.Plugin.EnableTextAtConversion,
			"config_version":              s.Plugin.ConfigVersion,
		},
		"chat_abilities": map[string]any{
			"enable_private_chat_tool": s.ChatAbilities.EnablePrivateChatTool,
			"enable_poke_tool":         s.ChatAbilities.EnablePokeTool,
			"enable_recall_tool":       s.ChatAbilities.EnableRecallTool,
			"enable_mute_tool":         s.ChatAbilities.EnableMuteTool,
			"enable_emoji_like_tool":   s.ChatAbilities.EnableEmojiLikeTool,
			"enable_forward_tool":      s.ChatAbilities.EnableForwardTool,
		},
		"client": map[string]any{
			"client_type":         s.Client.ClientType,
			"server":              s.Client.Server,
			"port":                s.Client.Port,
			"token":               s.Client.Token,
			"heartbeat_interval":  s.Client.HeartbeatInterval,
			"reconnect_delay_sec": s.Client.ReconnectDelaySec,
			"action_timeout_sec":  s.Client.ActionTimeoutSec,
			"connection_id":       s.Client.ConnectionID,
		},
		"notice": map[string]any{
			"enabled":                     s.Notice.Enabled,
			"enable_poke":                 s.Notice.EnablePoke,
			"enable_friend_recall":        s.Notice.EnableFriendRecall,
			"enable_group_recall":         s.Notice.EnableGroupRecall,
			"enable_group_ban":            s.Notice.EnableGroupBan,
			"enable_group_msg_emoji_like": s.Notice.EnableGroupMsgEmojiLike,
			"enable_group_upload":         s.Notice.EnableGroupUpload,
			"enable_group_increase":       s.Notice.EnableGroupIncrease,
			"enable_group_decrease":       s.Notice.EnableGroupDecrease,
			"enable_group_admin":          s.Notice.EnableGroupAdmin,
			"enable_essence":              s.Notice.EnableEssence,
			"enable_group_name":           s.Notice.EnableGroupName,
		},
		"filters": map[string]any{
			"ban_user_id":               append([]string{}, s.Filters.BanUserID...),
			"ban_qq_bot":                s.Filters.BanQQBot,
			"regex_filter_enabled":      s.Filters.RegexFilterEnabled,
			"regex_filter_mode":         s.Filters.RegexFilterMode,
			"regex_filter_patterns":     append([]string{}, s.Filters.RegexFilterPatterns...),
			"regex_filter_show_dropped": s.Filters.RegexFilterShowDropped,
		},
		"debug": map[string]any{
			"enable_ada_debug_raw_message_log":          s.Debug.EnableAdaDebugRawMessageLog,
			"enable_ada_debug_raw_outbound_message_log": s.Debug.EnableAdaDebugRawOutboundMessageLog,
			"ignore_self_message":                       s.Debug.IgnoreSelfMessage,
		},
		"mute": map[string]any{
			"admin_users":    append([]string{}, s.Mute.AdminUsers...),
			"allowed_groups": append([]string{}, s.Mute.AllowedGroups...),
			"min_duration":   s.Mute.MinDuration,
			"max_duration":   s.Mute.MaxDuration,
		},
	}
}

// ParseSettings 从原始 map 解析并迁移旧键，按上游 Pydantic 模型执行严格校验
func ParseSettings(raw map[string]any) (Settings, error) {
	s := DefaultSettings()
	if raw == nil {
		return s, nil
	}
	for _, sectionName := range []string{
		"plugin", "chat_abilities", "client", "notice", "filters", "debug", "mute",
		"chat", "luma_client", "napcat_server", "connection",
	} {
		if value, exists := raw[sectionName]; exists && value != nil && asMap(value) == nil {
			return Settings{}, fmt.Errorf("%s 必须为配置对象", sectionName)
		}
	}
	if rawPlugin := asMap(raw["plugin"]); rawPlugin != nil {
		if versionVal, exists := rawPlugin["config_version"]; exists {
			if _, err := parseSettingString(versionVal); err != nil {
				return Settings{}, fmt.Errorf("plugin.config_version: %w", err)
			}
		}
	}

	migrated := migrateLegacyConfig(raw)
	if plugin := asMap(migrated["plugin"]); plugin != nil {
		if err := parseSettingBoolField(plugin, "plugin", "enabled", &s.Plugin.Enabled); err != nil {
			return Settings{}, err
		}
		if err := parseSettingEnumField(plugin, "plugin", "qq_face_parse_mode", []string{"description", "emoji"}, false, &s.Plugin.QQFaceParseMode); err != nil {
			return Settings{}, err
		}
		if err := parseSettingBoolField(plugin, "plugin", "enable_text_face_conversion", &s.Plugin.EnableTextFaceConversion); err != nil {
			return Settings{}, err
		}
		if err := parseSettingBoolField(plugin, "plugin", "enable_text_at_conversion", &s.Plugin.EnableTextAtConversion); err != nil {
			return Settings{}, err
		}
		if rawVersion, exists := plugin["config_version"]; exists {
			version, err := parseSettingString(rawVersion)
			if err != nil {
				return Settings{}, fmt.Errorf("plugin.config_version: %w", err)
			}
			if version == "" {
				version = SupportedConfigVersion
			}
			s.Plugin.ConfigVersion = version
		}
	}
	if chat := asMap(migrated["chat_abilities"]); chat != nil {
		for _, item := range []struct {
			key string
			dst *bool
		}{
			{"enable_private_chat_tool", &s.ChatAbilities.EnablePrivateChatTool},
			{"enable_poke_tool", &s.ChatAbilities.EnablePokeTool},
			{"enable_recall_tool", &s.ChatAbilities.EnableRecallTool},
			{"enable_mute_tool", &s.ChatAbilities.EnableMuteTool},
			{"enable_emoji_like_tool", &s.ChatAbilities.EnableEmojiLikeTool},
			{"enable_forward_tool", &s.ChatAbilities.EnableForwardTool},
		} {
			if err := parseSettingBoolField(chat, "chat_abilities", item.key, item.dst); err != nil {
				return Settings{}, err
			}
		}
	}
	if client := asMap(migrated["client"]); client != nil {
		if err := parseSettingEnumField(client, "client", "client_type", []string{"auto", "onebot_v11", "napcat", "snowluma"}, true, &s.Client.ClientType); err != nil {
			return Settings{}, err
		}
		if rawServer, exists := client["server"]; exists {
			server, err := parseSettingString(rawServer)
			if err != nil {
				return Settings{}, fmt.Errorf("client.server: %w", err)
			}
			if server == "" {
				server = DefaultClientHost
			}
			s.Client.Server = server
		}
		if err := parseSettingIntField(client, "client", "port", 1, 65535, true, &s.Client.Port); err != nil {
			return Settings{}, err
		}
		if err := parseSettingStringField(client, "client", "token", &s.Client.Token); err != nil {
			return Settings{}, err
		}
		if err := parseSettingPositiveFloatField(client, "client", "heartbeat_interval", &s.Client.HeartbeatInterval); err != nil {
			return Settings{}, err
		}
		if err := parseSettingPositiveFloatField(client, "client", "reconnect_delay_sec", &s.Client.ReconnectDelaySec); err != nil {
			return Settings{}, err
		}
		if err := parseSettingPositiveFloatField(client, "client", "action_timeout_sec", &s.Client.ActionTimeoutSec); err != nil {
			return Settings{}, err
		}
		if err := parseSettingStringField(client, "client", "connection_id", &s.Client.ConnectionID); err != nil {
			return Settings{}, err
		}
	}
	if notice := asMap(migrated["notice"]); notice != nil {
		for _, item := range []struct {
			key string
			dst *bool
		}{
			{"enabled", &s.Notice.Enabled},
			{"enable_poke", &s.Notice.EnablePoke},
			{"enable_friend_recall", &s.Notice.EnableFriendRecall},
			{"enable_group_recall", &s.Notice.EnableGroupRecall},
			{"enable_group_ban", &s.Notice.EnableGroupBan},
			{"enable_group_msg_emoji_like", &s.Notice.EnableGroupMsgEmojiLike},
			{"enable_group_upload", &s.Notice.EnableGroupUpload},
			{"enable_group_increase", &s.Notice.EnableGroupIncrease},
			{"enable_group_decrease", &s.Notice.EnableGroupDecrease},
			{"enable_group_admin", &s.Notice.EnableGroupAdmin},
			{"enable_essence", &s.Notice.EnableEssence},
			{"enable_group_name", &s.Notice.EnableGroupName},
		} {
			if err := parseSettingBoolField(notice, "notice", item.key, item.dst); err != nil {
				return Settings{}, err
			}
		}
	}
	if filters := asMap(migrated["filters"]); filters != nil {
		if rawBanUsers, exists := filters["ban_user_id"]; exists {
			users, err := parseSettingBanUserIDs(rawBanUsers)
			if err != nil {
				return Settings{}, fmt.Errorf("filters.ban_user_id: %w", err)
			}
			s.Filters.BanUserID = users
		}
		if err := parseSettingBoolField(filters, "filters", "ban_qq_bot", &s.Filters.BanQQBot); err != nil {
			return Settings{}, err
		}
		if err := parseSettingBoolField(filters, "filters", "regex_filter_enabled", &s.Filters.RegexFilterEnabled); err != nil {
			return Settings{}, err
		}
		if err := parseSettingEnumField(filters, "filters", "regex_filter_mode", []string{"blacklist", "whitelist"}, false, &s.Filters.RegexFilterMode); err != nil {
			return Settings{}, err
		}
		if rawPatterns, exists := filters["regex_filter_patterns"]; exists {
			patterns, err := parseSettingStringList(rawPatterns)
			if err != nil {
				return Settings{}, fmt.Errorf("filters.regex_filter_patterns: %w", err)
			}
			s.Filters.RegexFilterPatterns = patterns
		}
		if err := parseSettingBoolField(filters, "filters", "regex_filter_show_dropped", &s.Filters.RegexFilterShowDropped); err != nil {
			return Settings{}, err
		}
	}
	if debug := asMap(migrated["debug"]); debug != nil {
		for _, item := range []struct {
			key string
			dst *bool
		}{
			{"enable_ada_debug_raw_message_log", &s.Debug.EnableAdaDebugRawMessageLog},
			{"enable_ada_debug_raw_outbound_message_log", &s.Debug.EnableAdaDebugRawOutboundMessageLog},
			{"ignore_self_message", &s.Debug.IgnoreSelfMessage},
		} {
			if err := parseSettingBoolField(debug, "debug", item.key, item.dst); err != nil {
				return Settings{}, err
			}
		}
	}
	if mute := asMap(migrated["mute"]); mute != nil {
		if rawAdmins, exists := mute["admin_users"]; exists {
			admins, err := parseSettingStringList(rawAdmins)
			if err != nil {
				return Settings{}, fmt.Errorf("mute.admin_users: %w", err)
			}
			s.Mute.AdminUsers = admins
		}
		if rawGroups, exists := mute["allowed_groups"]; exists {
			groups, err := parseSettingStringList(rawGroups)
			if err != nil {
				return Settings{}, fmt.Errorf("mute.allowed_groups: %w", err)
			}
			s.Mute.AllowedGroups = groups
		}
		if err := parseSettingIntField(mute, "mute", "min_duration", 1, 0, false, &s.Mute.MinDuration); err != nil {
			return Settings{}, err
		}
		if err := parseSettingIntField(mute, "mute", "max_duration", 1, 0, false, &s.Mute.MaxDuration); err != nil {
			return Settings{}, err
		}
	}
	if s.Plugin.ConfigVersion != SupportedConfigVersion && s.Plugin.ConfigVersion != "" {
		s.Plugin.ConfigVersion = SupportedConfigVersion
	}
	return s, nil
}

func migrateLegacyConfig(raw map[string]any) map[string]any {
	out := cloneMap(raw)
	plugin := asMap(out["plugin"])
	if plugin == nil {
		plugin = map[string]any{}
	} else {
		plugin = cloneMap(plugin)
	}
	debug := asMap(out["debug"])
	if debug == nil {
		debug = map[string]any{}
	} else {
		debug = cloneMap(debug)
	}
	chatAbilities := asMap(out["chat_abilities"])
	if chatAbilities == nil {
		chatAbilities = map[string]any{}
	} else {
		chatAbilities = cloneMap(chatAbilities)
	}
	filters := asMap(out["filters"])
	if filters == nil {
		filters = map[string]any{}
	} else {
		filters = cloneMap(filters)
	}
	notice := asMap(out["notice"])
	if notice == nil {
		notice = map[string]any{}
	}
	mute := asMap(out["mute"])
	if mute == nil {
		mute = map[string]any{}
	}
	client := asMap(out["client"])
	if client == nil {
		client = map[string]any{}
	} else {
		client = cloneMap(client)
	}

	abilityKeys := []string{
		"enable_private_chat_tool", "enable_poke_tool", "enable_recall_tool",
		"enable_mute_tool", "enable_emoji_like_tool", "enable_forward_tool",
	}
	for _, key := range abilityKeys {
		if value, ok := plugin[key]; ok {
			delete(plugin, key)
			if _, exists := chatAbilities[key]; !exists {
				chatAbilities[key] = value
			}
		}
	}
	debugKeys := []string{
		"enable_ada_debug_raw_message_log",
		"enable_ada_debug_raw_outbound_message_log",
		"ignore_self_message",
	}
	for _, key := range debugKeys {
		if value, ok := plugin[key]; ok {
			delete(plugin, key)
			if _, exists := debug[key]; !exists {
				debug[key] = value
			}
		}
	}
	if value, ok := filters["ignore_self_message"]; ok {
		delete(filters, "ignore_self_message")
		if _, exists := debug["ignore_self_message"]; !exists {
			debug["ignore_self_message"] = value
		}
	}
	if chat := asMap(out["chat"]); chat != nil {
		if _, ok := filters["ban_qq_bot"]; !ok {
			if value, exists := chat["ban_qq_bot"]; exists {
				filters["ban_qq_bot"] = value
			}
		}
	}

	var legacy map[string]any
	for _, key := range []string{"luma_client", "napcat_server", "connection"} {
		if section := asMap(out[key]); section != nil && len(section) > 0 {
			legacy = section
			delete(out, key)
			break
		}
	}
	if legacy != nil {
		known := map[string]struct{}{
			"client_type": {}, "server": {}, "port": {}, "token": {},
			"heartbeat_interval": {}, "reconnect_delay_sec": {},
			"action_timeout_sec": {}, "connection_id": {},
		}
		for legacyKey, legacyValue := range legacy {
			target := legacyKey
			switch legacyKey {
			case "host":
				target = "server"
			case "access_token":
				target = "token"
			}
			if _, ok := known[target]; !ok {
				continue
			}
			if _, exists := client[target]; !exists {
				if canonical, exists := legacy[target]; exists {
					legacyValue = canonical
				}
				client[target] = legacyValue
			}
		}
	}

	if version := asString(plugin["config_version"]); version != "" && version != SupportedConfigVersion {
		plugin["config_version"] = SupportedConfigVersion
	}
	out["plugin"] = plugin
	out["chat_abilities"] = chatAbilities
	out["client"] = client
	out["debug"] = debug
	out["filters"] = filters
	out["notice"] = notice
	out["mute"] = mute
	return out
}

func (c ClientConfig) BuildWSURL() string {
	host := c.Server
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return "ws://" + net.JoinHostPort(host, strconv.Itoa(c.Port))
}

var strictConfigIntPattern = regexp.MustCompile(`^([+-]?[0-9]+)(?:\.0+)?$`)

func parseSettingBoolField(section map[string]any, sectionName, key string, dst *bool) error {
	val, exists := section[key]
	if !exists {
		return nil
	}
	if val == nil {
		return fmt.Errorf("%s.%s: 字段值不能为空", sectionName, key)
	}
	parsed, err := platformio.ParseNativeConfigBool(val)
	if err != nil {
		return fmt.Errorf("%s.%s: %w", sectionName, key, err)
	}
	*dst = parsed
	return nil
}

func parseSettingString(value any) (string, error) {
	if value == nil {
		return "", fmt.Errorf("字段值不能为空")
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("必须为字符串")
	}
	return strings.TrimSpace(text), nil
}

func parseSettingStringField(section map[string]any, sectionName, key string, dst *string) error {
	val, exists := section[key]
	if !exists {
		return nil
	}
	parsed, err := parseSettingString(val)
	if err != nil {
		return fmt.Errorf("%s.%s: %w", sectionName, key, err)
	}
	*dst = parsed
	return nil
}

func parseSettingEnumField(section map[string]any, sectionName, key string, allowed []string, caseInsensitive bool, dst *string) error {
	val, exists := section[key]
	if !exists {
		return nil
	}
	text, err := parseSettingString(val)
	if err != nil {
		return fmt.Errorf("%s.%s: %w", sectionName, key, err)
	}
	if caseInsensitive {
		text = strings.ToLower(text)
	}
	if !slices.Contains(allowed, text) {
		return fmt.Errorf("%s.%s: 必须为以下选项之一：%v", sectionName, key, allowed)
	}
	*dst = text
	return nil
}

func parseSettingIntField(section map[string]any, sectionName, key string, minVal, maxVal int, hasMax bool, dst *int) error {
	val, exists := section[key]
	if !exists {
		return nil
	}
	if val == nil {
		return fmt.Errorf("%s.%s: 字段值不能为空", sectionName, key)
	}
	parsed, ok := parseStrictInt(val)
	if !ok {
		return fmt.Errorf("%s.%s: 必须为整数", sectionName, key)
	}
	if parsed < minVal {
		return fmt.Errorf("%s.%s: 必须大于或等于 %d", sectionName, key, minVal)
	}
	if hasMax && parsed > maxVal {
		return fmt.Errorf("%s.%s: 必须小于或等于 %d", sectionName, key, maxVal)
	}
	*dst = parsed
	return nil
}

func parseSettingPositiveFloatField(section map[string]any, sectionName, key string, dst *float64) error {
	val, exists := section[key]
	if !exists {
		return nil
	}
	if val == nil {
		return fmt.Errorf("%s.%s: 字段值不能为空", sectionName, key)
	}
	parsed, ok := parseStrictFloat(val)
	if !ok {
		return fmt.Errorf("%s.%s: 必须为有效数字", sectionName, key)
	}
	if parsed <= 0 {
		return fmt.Errorf("%s.%s: 必须大于 0", sectionName, key)
	}
	*dst = parsed
	return nil
}

func parseStrictInt(value any) (int, bool) {
	switch v := value.(type) {
	case bool:
		return 0, false
	case int:
		return v, true
	case int64:
		return int(v), int64(int(v)) == v
	case float64:
		limit := math.Ldexp(1, strconv.IntSize-1)
		if math.IsNaN(v) || math.IsInf(v, 0) || v < -limit || v >= limit || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), int64(int(n)) == n
		}
		if f, err := v.Float64(); err == nil {
			return parseStrictInt(f)
		}
		return 0, false
	case string:
		match := strictConfigIntPattern.FindStringSubmatch(strings.TrimSpace(v))
		if match == nil {
			return 0, false
		}
		n, err := strconv.Atoi(match[1])
		return n, err == nil
	default:
		return 0, false
	}
}

func parseStrictFloat(value any) (float64, bool) {
	var n float64
	switch v := value.(type) {
	case bool:
		return 0, false
	case float64:
		n = v
	case float32:
		n = float64(v)
	case int:
		n = float64(v)
	case int64:
		n = float64(v)
	case json.Number:
		parsed, err := v.Float64()
		if err != nil {
			return 0, false
		}
		n = parsed
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, false
		}
		n = parsed
	default:
		return 0, false
	}
	return n, !math.IsInf(n, 0) && !math.IsNaN(n)
}

func parseSettingBanUserIDs(value any) ([]string, error) {
	if value == nil {
		return nil, fmt.Errorf("字段值不能为空")
	}
	var items []any
	switch typed := value.(type) {
	case []string:
		items = make([]any, len(typed))
		for i, v := range typed {
			items[i] = v
		}
	case []any:
		items = typed
	default:
		return nil, fmt.Errorf("必须是 QQ 号列表")
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		id, ok := parsePositiveQQID(item)
		if !ok {
			return nil, fmt.Errorf("中的 QQ 号必须是正整数")
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

func parsePositiveQQID(value any) (string, bool) {
	switch v := value.(type) {
	case int:
		if v <= 0 {
			return "", false
		}
		return strconv.Itoa(v), true
	case int64:
		if v <= 0 {
			return "", false
		}
		return strconv.FormatInt(v, 10), true
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return strconv.FormatInt(n, 10), true
		}
		return "", false
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 1 || v >= math.Ldexp(1, 63) {
			return "", false
		}
		return strconv.FormatInt(int64(v), 10), true
	case string:
		text := strings.TrimSpace(v)
		if text == "" {
			return "", false
		}
		for i := 0; i < len(text); i++ {
			if text[i] < '0' || text[i] > '9' {
				return "", false
			}
		}
		n, err := strconv.ParseUint(text, 10, 64)
		if err != nil || n == 0 {
			return "", false
		}
		return strconv.FormatUint(n, 10), true
	default:
		return "", false
	}
}

func parseSettingStringList(value any) ([]string, error) {
	if value == nil {
		return nil, fmt.Errorf("字段值不能为空")
	}
	var out []string
	switch typed := value.(type) {
	case []string:
		out = make([]string, 0, len(typed))
		for _, item := range typed {
			text := strings.TrimSpace(item)
			if text != "" && !slices.Contains(out, text) {
				out = append(out, text)
			}
		}
		return out, nil
	case []any:
		out = make([]string, 0, len(typed))
		for i, item := range typed {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("第 %d 项必须为字符串", i+1)
			}
			text := strings.TrimSpace(s)
			if text != "" && !slices.Contains(out, text) {
				out = append(out, text)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("必须为列表")
	}
}

func normalizeClientType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "auto", "onebot_v11", "napcat", "snowluma":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return "auto"
	}
}

func normalizeRegexMode(value string) string {
	if strings.TrimSpace(value) == "whitelist" {
		return "whitelist"
	}
	return "blacklist"
}

func asMap(value any) map[string]any {
	if typed, ok := value.(map[string]any); ok {
		return typed
	}
	return nil
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(src))
	for key, value := range src {
		out[key] = value
	}
	return out
}

func asString(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case fmt.Stringer:
		return strings.TrimSpace(typed.String())
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return strconv.FormatInt(int64(typed), 10)
	case bool:
		if typed {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

func asBool(value any, fallback bool) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "true", "1", "yes", "on", "enabled":
			return true
		case "false", "0", "no", "off", "disabled":
			return false
		}
	}
	return fallback
}

func asInt(value any, fallback int) int {
	switch typed := value.(type) {
	case int:
		return typed
	case int64:
		return int(typed)
	case float64:
		return int(typed)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(typed)); err == nil {
			return n
		}
	}
	return fallback
}

func asFloat(value any, fallback float64) float64 {
	switch typed := value.(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case string:
		if n, err := strconv.ParseFloat(strings.TrimSpace(typed), 64); err == nil {
			return n
		}
	}
	return fallback
}

func asStringSlice(value any) []string {
	switch typed := value.(type) {
	case []string:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text := strings.TrimSpace(item); text != "" {
				out = append(out, text)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text := asString(item); text != "" {
				out = append(out, text)
			}
		}
		return out
	default:
		return []string{}
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
