package snowluma

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"MaiGo/internal/platform_io"
)

// EncodeOutboundSegments 将出站封装转为 OneBot message 段列表
func EncodeOutboundSegments(ctx context.Context, outbound platformio.OutboundMessageEnvelope) ([]map[string]any, error) {
	segments := make([]map[string]any, 0, len(outbound.Segments)+1)
	for _, segment := range outbound.Segments {
		data := asMap(segment.Data)
		switch segment.Kind {
		case platformio.SegmentText:
			if segment.Text == "" {
				continue
			}
			segments = append(segments, map[string]any{
				"type": "text",
				"data": map[string]any{"text": segment.Text},
			})
		case platformio.SegmentReply:
			// 引用走独立段；缺 id 时整段丢弃，不能退化成正文文本
			raw, _ := segment.Data.(string)
			id := firstNonEmpty(asString(data["target_message_id"]), segmentExtra(segment, "target_message_id"), segmentExtra(segment, "id"), segment.Text, raw)
			if number, err := strconv.ParseInt(id, 10, 64); id == "" || strings.HasPrefix(id, "qq-") || (err == nil && number == 0) {
				continue
			}
			segments = append(segments, map[string]any{
				"type": "reply",
				"data": map[string]any{"id": id},
			})
		case platformio.SegmentAt:
			qq := firstNonEmpty(segment.AtUserID, asString(data["target_user_id"]))
			if qq == "" {
				continue
			}
			segments = append(segments, map[string]any{
				"type": "at",
				"data": map[string]any{"qq": qq},
			})
		case platformio.SegmentImage, platformio.SegmentEmoji:
			encoded := strings.TrimSpace(segmentExtra(segment, "binary_data_base64"))
			if encoded == "" {
				binary, err := platformio.SegmentMediaBase64(ctx, segment)
				if err != nil {
					return nil, fmt.Errorf("编码 OneBot 图片段失败: %w", err)
				}
				encoded = binary
			}
			if encoded == "" {
				return nil, fmt.Errorf("OneBot 图片段内容为空")
			}
			data := map[string]any{"file": "base64://" + encoded, "sub_type": 0}
			if segment.Kind == platformio.SegmentEmoji || segmentExtra(segment, "sub_type") == "1" {
				data["sub_type"] = 1
				data["summary"] = "[动画表情]"
			}
			segments = append(segments, map[string]any{
				"type": "image",
				"data": data,
			})
		case platformio.SegmentVoice, platformio.SegmentRecord, platformio.SegmentVideo:
			kind := "record"
			if segment.Kind == platformio.SegmentVideo {
				kind = "video"
			}
			file := mediaReference(segment, data)
			if binary := firstNonEmpty(segmentExtra(segment, "binary_data_base64"), segmentExtra(segment, "base64")); binary != "" {
				file = "base64://" + binary
			}
			if file == "" {
				segments = append(segments, outboundText("["+string(segment.Kind)+"]"))
				continue
			}
			segments = append(segments, map[string]any{"type": kind, "data": map[string]any{"file": file}})
		case platformio.SegmentFace:
			raw, _ := segment.Data.(string)
			id := firstNonEmpty(asString(data["id"]), segmentExtra(segment, "id"), raw, segment.Text)
			if id != "" {
				segments = append(segments, map[string]any{"type": "face", "data": map[string]any{"id": id}})
			}
		case platformio.SegmentJSON:
			value := segment.Data
			if value == nil {
				value = segment.Text
			}
			card, err := outboundJSONCard(value)
			if err != nil {
				return nil, err
			}
			segments = append(segments, card)
		case platformio.SegmentFile:
			if file := mediaReference(segment, data); file != "" {
				fields := map[string]any{"file": file}
				for _, key := range []string{"name", "thumb"} {
					if value := firstNonEmpty(asString(data[key]), segmentExtra(segment, key)); value != "" {
						fields[key] = value
					}
				}
				segments = append(segments, map[string]any{"type": "file", "data": fields})
			} else {
				segments = append(segments, outboundText("[file]"))
			}
		case platformio.SegmentForward:
			nodes, err := encodeForwardNodes(ctx, []platformio.Segment{segment}, "")
			if err != nil {
				return nil, err
			}
			segments = append(segments, nodes...)
		case platformio.SegmentDict:
			part, err := encodeCustomSegment(ctx, data)
			if err != nil {
				return nil, err
			}
			segments = append(segments, part...)
		default:
			if segment.Text != "" {
				segments = append(segments, outboundText(segment.Text))
			}
		}
	}
	if len(segments) == 0 && outbound.PlainText != "" {
		segments = append(segments, map[string]any{
			"type": "text",
			"data": map[string]any{"text": outbound.PlainText},
		})
	}
	return segments, nil
}

func encodeCustomSegment(ctx context.Context, data map[string]any) ([]map[string]any, error) {
	kind := asString(data["type"])
	value := data["data"]
	fields := asMap(value)
	switch kind {
	case "json", "file", "video", "face":
		segment := platformio.Segment{Kind: platformio.SegmentKind(kind), Data: value}
		if binary := asString(fields["binary_data_base64"]); binary != "" {
			segment.Extra = map[string]string{"binary_data_base64": binary}
		}
		return EncodeOutboundSegments(ctx, platformio.OutboundMessageEnvelope{Segments: []platformio.Segment{segment}})
	case "music":
		provider := asString(fields["type"])
		if provider != "qq" {
			provider = "163"
		}
		if id := firstNonEmpty(asString(fields["id"]), asString(value)); id != "" {
			return []map[string]any{{"type": "music", "data": map[string]any{"type": provider, "id": id}}}, nil
		}
	case "voiceurl", "imageurl", "videourl":
		media := strings.TrimSuffix(kind, "url")
		if media == "voice" {
			media = "record"
		}
		if reference := mediaReference(platformio.Segment{Data: value}, fields); reference != "" {
			return []map[string]any{{"type": media, "data": map[string]any{"file": reference}}}, nil
		}
	case "image", "record", "at", "reply":
		if fields != nil {
			return []map[string]any{{"type": kind, "data": fields}}, nil
		}
	}
	return []map[string]any{outboundText("[unsupported:" + firstNonEmpty(kind, "dict") + "]")}, nil
}

func outboundText(text string) map[string]any {
	return map[string]any{"type": "text", "data": map[string]any{"text": text}}
}

func outboundJSONCard(value any) (map[string]any, error) {
	raw, ok := value.(string)
	if !ok {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("JSON 卡片内容无法序列化: %w", err)
		}
		raw = string(data)
	}
	var card map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &card); err != nil || len(card) == 0 {
		return nil, fmt.Errorf("JSON 卡片内容必须是非空对象")
	}
	return map[string]any{"type": "json", "data": map[string]any{"data": raw}}, nil
}

func mediaReference(segment platformio.Segment, data map[string]any) string {
	raw, _ := segment.Data.(string)
	file := firstNonEmpty(asString(data["file"]), segmentExtra(segment, "file"), asString(data["path"]),
		segmentExtra(segment, "path"), asString(data["url"]), segment.URL, raw)
	if file == "" || strings.HasPrefix(file, "base64://") || strings.HasPrefix(file, "file://") ||
		strings.HasPrefix(file, "http://") || strings.HasPrefix(file, "https://") {
		return file
	}
	return "file://" + file
}

type outboundAction struct {
	name   string
	params map[string]any
}

func buildOutboundActions(ctx context.Context, profile ClientProfile, outbound platformio.OutboundMessageEnvelope, accountID string) ([]outboundAction, error) {
	chatType, target := outbound.ChatType, outbound.TargetID
	config := outbound.MessageInfo.AdditionalConfig
	if group := outbound.MessageInfo.GroupInfo; group != nil && group.GroupID != "" {
		chatType, target = platformio.ChatTypeGroup, group.GroupID
	} else if groupID := asString(config["platform_io_target_group_id"]); groupID != "" {
		chatType, target = platformio.ChatTypeGroup, groupID
	} else if chatType != platformio.ChatTypeGroup {
		target = firstNonEmpty(asString(config["platform_io_target_user_id"]), asString(config["target_user_id"]), target)
	}
	if target == "" {
		return nil, fmt.Errorf("出站消息缺少目标 ID")
	}
	for _, segment := range outbound.Segments {
		if segment.Kind != platformio.SegmentForward {
			continue
		}
		nodes, err := encodeForwardNodes(ctx, outbound.Segments, accountID)
		if err != nil {
			return nil, err
		}
		name, key := "send_private_forward_msg", "user_id"
		if chatType == platformio.ChatTypeGroup {
			name, key = "send_group_forward_msg", "group_id"
		}
		return []outboundAction{{name, map[string]any{key: target, profile.ForwardParamKey: nodes}}}, nil
	}
	segments, err := EncodeOutboundSegments(ctx, outbound)
	if err != nil {
		return nil, err
	}
	var actions []outboundAction
	flush := func(batch []map[string]any) {
		if len(batch) == 0 {
			return
		}
		name, params := ResolveSendAction(profile, chatType, target, batch)
		actions = append(actions, outboundAction{name, params})
	}
	start := 0
	if profile.SplitFileUpload {
		for index, segment := range segments {
			if segment["type"] != "file" {
				continue
			}
			flush(segments[start:index])
			name, key := "upload_private_file", "user_id"
			if chatType == platformio.ChatTypeGroup {
				name, key = "upload_group_file", "group_id"
			}
			data := asMap(segment["data"])
			params := map[string]any{key: target, "file": data["file"]}
			if name := data["name"]; name != nil {
				params["name"] = name
			}
			actions = append(actions, outboundAction{name, params})
			start = index + 1
		}
	}
	flush(segments[start:])
	if len(actions) == 0 {
		return nil, fmt.Errorf("消息内容为空")
	}
	return actions, nil
}

func mergeAdjacentMentions(segments []map[string]any) []map[string]any {
	result := make([]map[string]any, 0, len(segments))
	lastTarget, mentionEnd := "", 0
	for _, segment := range segments {
		data := asMap(segment["data"])
		switch segment["type"] {
		case "at":
			target := asString(data["qq"])
			if target != "" && target == lastTarget {
				result = result[:mentionEnd]
				continue
			}
			lastTarget, mentionEnd = target, len(result)+1
		case "text":
			if strings.Trim(rawString(data["text"]), " \t") != "" {
				lastTarget = ""
			}
		default:
			lastTarget = ""
		}
		result = append(result, segment)
	}
	return result
}

func encodeForwardNodes(ctx context.Context, segments []platformio.Segment, accountID string) ([]map[string]any, error) {
	nodes := make([]map[string]any, 0)
	add := func(user, name string, content []platformio.Segment) error {
		parts, err := EncodeOutboundSegments(ctx, platformio.OutboundMessageEnvelope{Segments: content})
		if err != nil {
			return err
		}
		nodes = append(nodes, map[string]any{"type": "node", "data": map[string]any{"uin": user, "name": name, "content": parts}})
		return nil
	}
	first := 0
	for index, segment := range segments {
		if segment.Kind != platformio.SegmentForward {
			continue
		}
		if first < index {
			if err := add(accountID, "MaiBot", segments[first:index]); err != nil {
				return nil, err
			}
		}
		for _, node := range segment.ForwardNodes {
			if err := add(node.UserID, firstNonEmpty(node.Nickname, node.Cardname, "QQ用户"), node.Segments); err != nil {
				return nil, err
			}
		}
		first = index + 1
	}
	if first < len(segments) {
		if err := add(accountID, "MaiBot", segments[first:]); err != nil {
			return nil, err
		}
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("合并转发缺少消息节点")
	}
	return nodes, nil
}

func segmentExtra(segment platformio.Segment, key string) string {
	if segment.Extra == nil {
		return ""
	}
	return segment.Extra[key]
}

// ResolveSendAction 按画像选择发送动作名与参数键
func ResolveSendAction(profile ClientProfile, chatType platformio.ChatType, targetID string, message []map[string]any) (string, map[string]any) {
	params := map[string]any{"message": message}
	if profile.MsgActionStyle == MsgActionStyleGeneric {
		if chatType == platformio.ChatTypeGroup {
			params["message_type"] = "group"
			params["group_id"] = targetID
		} else {
			params["message_type"] = "private"
			params["user_id"] = targetID
		}
		return "send_msg", params
	}
	if chatType == platformio.ChatTypeGroup {
		params["group_id"] = targetID
		return "send_group_msg", params
	}
	params["user_id"] = targetID
	return "send_private_msg", params
}
