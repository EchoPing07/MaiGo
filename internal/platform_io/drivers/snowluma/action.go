package snowluma

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ActionService OneBot 动作封装，对齐 Python QQActionService
type ActionService struct {
	transport *Transport
	profile   *ProfileState
}

func NewActionService(transport *Transport, profile *ProfileState) *ActionService {
	return &ActionService{transport: transport, profile: profile}
}

func (s *ActionService) Call(ctx context.Context, action string, params map[string]any) (map[string]any, error) {
	if s == nil || s.transport == nil {
		return nil, ErrNotConnected
	}
	if params == nil {
		params = map[string]any{}
	}
	normalized := make(map[string]any, len(params))
	for key, value := range params {
		normalized[key] = value
	}
	if s.profile != nil && s.profile.Profile().ClientType == OneBotV11Profile.ClientType {
		if err := requireStandardAction(action, normalized); err != nil {
			return nil, err
		}
		for _, key := range []string{"user_id", "group_id", "message_id"} {
			raw, ok := normalized[key]
			if !ok {
				continue
			}
			n, err := coerceInt(raw)
			if err != nil {
				return nil, fmt.Errorf("%s.%s 必须是整数 ID", action, key)
			}
			normalized[key] = n
		}
	}
	response, err := s.transport.CallAction(ctx, action, normalized)
	if err != nil {
		return nil, fmt.Errorf("对端动作执行失败: action=%s error=%w", action, err)
	}
	if strings.ToLower(asString(response["status"])) != "ok" || asInt(response["retcode"], 0) != 0 {
		message := firstNonEmpty(asString(response["wording"]), asString(response["message"]), "unknown")
		return nil, fmt.Errorf("对端动作返回失败: action=%s message=%s", action, message)
	}
	if err := s.confirmGroupDelivery(ctx, action, normalized, response); err != nil {
		return nil, err
	}
	return response, nil
}

var standardActions = map[string]bool{
	"send_private_msg": true, "send_group_msg": true, "send_msg": true, "delete_msg": true, "get_msg": true,
	"get_forward_msg": true, "send_like": true, "set_group_kick": true, "set_group_ban": true,
	"set_group_anonymous_ban": true, "set_group_whole_ban": true, "set_group_admin": true,
	"set_group_anonymous": true, "set_group_card": true, "set_group_name": true, "set_group_leave": true,
	"set_group_special_title": true, "set_friend_add_request": true, "set_group_add_request": true,
	"get_login_info": true, "get_stranger_info": true, "get_friend_list": true, "get_group_info": true,
	"get_group_list": true, "get_group_member_info": true, "get_group_member_list": true,
	"get_group_honor_info": true, "get_cookies": true, "get_csrf_token": true, "get_credentials": true,
	"get_record": true, "get_image": true, "can_send_image": true, "can_send_record": true, "get_status": true,
	"get_version_info": true, "set_restart": true, "clean_cache": true,
}

func requireStandardAction(action string, params map[string]any) error {
	if !standardActions[action] {
		return fmt.Errorf("OneBot v11 标准模式不支持扩展动作: %s", action)
	}
	switch action {
	case "send_msg", "send_private_msg", "send_group_msg":
		message := params["message"]
		if text, ok := message.(string); ok {
			var err error
			message, err = parseCQMessage(text)
			if err != nil {
				return err
			}
		}
		items := segmentItems(message)
		if items == nil {
			return fmt.Errorf("发送消息必须是字符串或消息段数组")
		}
		for _, item := range items {
			data := asMap(item)
			if data == nil {
				return fmt.Errorf("消息段必须为对象")
			}
			kind := asString(data["type"])
			switch kind {
			case "text", "face", "image", "record", "video", "at", "rps", "dice", "shake",
				"poke", "anonymous", "share", "contact", "location", "music", "reply",
				"forward", "node", "xml", "json":
			default:
				return fmt.Errorf("OneBot v11 标准模式不支持消息段: %s", kind)
			}
		}
	}
	return nil
}

func (s *ActionService) CallData(ctx context.Context, action string, params map[string]any) (any, error) {
	response, err := s.Call(ctx, action, params)
	if err != nil {
		return nil, err
	}
	return response["data"], nil
}

func (s *ActionService) SafeCallData(ctx context.Context, action string, params map[string]any) any {
	data, err := s.CallData(ctx, action, params)
	if err != nil {
		return nil
	}
	return data
}

func (s *ActionService) confirmGroupDelivery(ctx context.Context, action string, params map[string]any, response map[string]any) error {
	if s == nil || s.profile == nil || s.profile.Profile().ClientType != SnowLumaProfile.ClientType {
		return nil
	}
	isGroupSend := action == "send_group_msg" || action == "send_group_forward_msg" ||
		((action == "send_msg" || action == "send_forward_msg") && params["group_id"] != nil && asString(params["group_id"]) != "")
	if !isGroupSend {
		return nil
	}
	data := asMap(response["data"])
	if data == nil {
		return fmt.Errorf("群消息投递未确认: action=%s 对端未返回有效消息 ID", action)
	}
	messageID := asString(data["message_id"])
	if messageID == "" || messageID == "0" {
		return fmt.Errorf("群消息投递未确认: action=%s 对端未返回有效消息 ID", action)
	}
	if n, err := strconv.ParseInt(strings.TrimPrefix(messageID, "-"), 10, 64); err != nil || n == 0 {
		return fmt.Errorf("群消息投递未确认: action=%s 对端未返回有效消息 ID", action)
	}
	detailResponse, err := s.transport.CallAction(ctx, "get_msg", map[string]any{"message_id": messageID})
	if err != nil {
		return fmt.Errorf("群消息投递未确认: action=%s message_id=%s 查询回执失败: %w", action, messageID, err)
	}
	detail := asMap(detailResponse["data"])
	sequence := asInt(detail["message_seq"], 0)
	if strings.ToLower(asString(detailResponse["status"])) != "ok" ||
		asInt(detailResponse["retcode"], 0) != 0 ||
		detail == nil ||
		asString(detail["message_type"]) != "group" ||
		asString(detail["group_id"]) != asString(params["group_id"]) ||
		asString(detail["message_id"]) != messageID ||
		sequence <= 0 {
		return fmt.Errorf("群消息投递未确认: action=%s message_id=%s 未取得对应群消息的真实序号", action, messageID)
	}
	return nil
}

func coerceInt(value any) (int64, error) {
	switch typed := value.(type) {
	case bool:
		return 0, fmt.Errorf("invalid bool")
	case int:
		return int64(typed), nil
	case int64:
		return typed, nil
	case float64:
		return int64(typed), nil
	case json.Number:
		return typed.Int64()
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed == "" {
			return 0, fmt.Errorf("empty")
		}
		return strconv.ParseInt(trimmed, 10, 64)
	default:
		return 0, fmt.Errorf("unsupported")
	}
}
