package messagecomponent

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// ForwardNodeFromPluginData 解析插件 SDK 的合并转发组件。
func ForwardNodeFromPluginData(data any) *ForwardNodeComponent {
	forward := &ForwardNodeComponent{}
	for _, item := range pluginSegmentItems(data) {
		node, ok := item.(map[string]any)
		if !ok {
			continue
		}
		content := []Component{}
		for _, raw := range pluginSegmentItems(node["content"]) {
			segment, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			content = append(content, pluginForwardComponent(segment))
		}
		if len(content) == 0 {
			content = append(content, TextComponent{Text: "[empty forward node]"})
		}
		nickname := pluginForwardString(node, "user_nickname")
		if nickname == "" {
			nickname = "未知用户"
		}
		forward.ForwardComponents = append(forward.ForwardComponents, ForwardComponent{
			UserID: pluginForwardOptionalString(node, "user_id"), UserNickname: nickname,
			UserCardname: pluginForwardOptionalString(node, "user_cardname"),
			MessageID:    pluginForwardString(node, "message_id"), Content: content,
		})
	}
	if len(forward.ForwardComponents) == 0 {
		return nil
	}
	return forward
}

func pluginForwardComponent(segment map[string]any) Component {
	data := segment["data"]
	switch segment["type"] {
	case "forward":
		if forward := ForwardNodeFromPluginData(data); forward != nil {
			return *forward
		}
	case "reply":
		if payload, ok := data.(map[string]any); ok {
			return ReplyComponent{
				TargetMessageID: pluginForwardString(payload, "target_message_id"),
				TargetContent:   pluginForwardOptionalString(payload, "target_message_content"),
				SenderID:        pluginForwardOptionalString(payload, "target_message_sender_id"),
				SenderNickname:  pluginForwardOptionalString(payload, "target_message_sender_nickname"),
				SenderCardname:  pluginForwardOptionalString(payload, "target_message_sender_cardname"),
			}
		}
	case "image", "emoji", "voice":
		binary, _ := base64.StdEncoding.DecodeString(pluginForwardValue(segment["binary_data_base64"]))
		hash, description := pluginForwardValue(segment["hash"]), pluginForwardValue(data)
		switch segment["type"] {
		case "image":
			return NewImageComponent(hash, description, binary)
		case "emoji":
			return NewEmojiComponent(hash, description, binary)
		default:
			voice := NewVoiceComponent(hash, description, binary)
			voice.Source = pluginForwardValue(segment["url"])
			return voice
		}
	case "face", "json", "video":
		return DictComponent{Data: segment}
	}
	sequence, err := FromDict([]any{segment})
	if err != nil {
		return DictComponent{Data: segment}
	}
	return sequence.Components[0]
}

func pluginForwardOptionalString(data map[string]any, key string) *string {
	value := pluginForwardString(data, key)
	if value == "" {
		return nil
	}
	return &value
}

func pluginSegmentItems(raw any) []any {
	switch items := raw.(type) {
	case []any:
		return items
	case []map[string]any:
		segments := make([]any, len(items))
		for index, item := range items {
			segments[index] = item
		}
		return segments
	default:
		return nil
	}
}

func pluginForwardString(data map[string]any, key string) string {
	return strings.TrimSpace(pluginForwardValue(data[key]))
}

func pluginForwardValue(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}
