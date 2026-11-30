package host

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"MaiGo/internal/common/database"
	"MaiGo/internal/platform_io/drivers/onebot"
	"MaiGo/internal/platform_io/drivers/snowluma"
	"MaiGo/internal/plugin_runtime/capabilities"

	"github.com/vmihailenco/msgpack/v5"
)

func (h *Host) registerSnowlumaTools(adapter *snowluma.Adapter) {
	if h.components == nil {
		return
	}
	abilities := adapter.Settings().ChatAbilities
	extensions := adapter.ClientProfile().ClientType != snowluma.OneBotV11Profile.ClientType
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	number := func(description string) map[string]any {
		return map[string]any{"type": "integer", "description": description}
	}
	message := text("目标消息 ID")
	type tool struct {
		name, description, scope string
		enabled                  bool
		properties               map[string]any
		required                 []string
	}
	for _, definition := range []tool{
		{"open_private_chat", "主动向指定 QQ 用户发送第一条私聊消息。", ComponentChatScopeAll, abilities.EnablePrivateChatTool,
			map[string]any{"user_id": text("QQ 号"), "message": text("私聊正文")}, []string{"user_id", "message"}},
		{"get_qq_by_msg_id", "根据当前聊天中的消息 ID 查询发送者的 QQ 号。", ComponentChatScopeAll, abilities.EnablePrivateChatTool,
			map[string]any{"msg_id": message}, []string{"msg_id"}},
		{"send_poke", "对指定消息的发送者发送戳一戳。", ComponentChatScopeAll, abilities.EnablePokeTool && extensions,
			map[string]any{"msg_id": message}, []string{"msg_id"}},
		{"recall_message", "撤回指定 QQ 消息。撤回他人消息需要群管理权限。", ComponentChatScopeAll, abilities.EnableRecallTool,
			map[string]any{"message_id": message}, []string{"message_id"}},
		{"mute", "禁言当前群聊中指定消息的发送者。群主、管理员和保护名单中的用户不会被禁言。", ComponentChatScopeGroup, abilities.EnableMuteTool,
			map[string]any{"msg_id": message, "duration": number("禁言秒数"), "reason": text("禁言原因")}, []string{"msg_id", "duration"}},
		{"react_emoji", "给指定群消息贴 QQ 表情，例如 76 表示赞。", ComponentChatScopeGroup, abilities.EnableEmojiLikeTool && extensions,
			map[string]any{"message_id": message, "emoji_id": number("QQ 表情 ID")}, []string{"message_id", "emoji_id"}},
		{"list_chat_streams", "列出活跃的 QQ 群聊和私聊，用于选择转发目标。", ComponentChatScopeAll, abilities.EnableForwardTool && extensions,
			map[string]any{}, nil},
		{"forward_messages", "按顺序打包消息和选定图片，合并转发到指定 QQ 群或私聊。", ComponentChatScopeAll, abilities.EnableForwardTool && extensions,
			map[string]any{
				"message_ids": map[string]any{"type": "array", "items": message},
				"attach_pic": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
					"msg_id": message, "media_index": text("上下文媒体索引"), "index": number("图片序号，从 0 开始"),
				}}},
				"target_group_id": text("目标群号"), "target_user_id": text("目标私聊 QQ 号"),
			}, nil},
	} {
		h.components.RegisterLocalComponent(&ComponentEntry{
			Name: definition.name, FullName: snowluma.PluginID + "." + definition.name,
			PluginID: snowluma.PluginID, ComponentType: ComponentTypeTool, ChatScope: definition.scope, Enabled: definition.enabled,
			Platforms: []string{snowluma.PlatformQQ}, InvokeMethod: "plugin.invoke_tool", Description: definition.description,
			TimeoutMS:     30000,
			ParametersRaw: map[string]any{"type": "object", "properties": definition.properties, "required": definition.required},
			localTool: func(ctx context.Context, args map[string]any, execution ToolExecutionContext) (any, error) {
				result, err := h.runSnowlumaTool(ctx, adapter, definition.name, args, execution)
				if err != nil {
					return map[string]any{"success": false, "error": err.Error()}, nil
				}
				result["success"] = true
				return result, nil
			},
		})
	}
}

func (h *Host) runSnowlumaTool(ctx context.Context, adapter *snowluma.Adapter, name string, args map[string]any, execution ToolExecutionContext) (map[string]any, error) {
	if execution.Platform != "" && execution.Platform != snowluma.PlatformQQ {
		return nil, fmt.Errorf("此工具仅支持 QQ")
	}
	session := firstNonEmptyText(execution.SessionID, execution.StreamID)
	switch name {
	case "list_chat_streams":
		return h.snowlumaStreams(ctx)
	case "forward_messages":
		return h.snowlumaForward(ctx, adapter, session, args)
	case "open_private_chat":
		id, err := positiveSnowlumaID(args["user_id"], "user_id")
		if err != nil {
			return nil, err
		}
		content := coerceToolStringArg(args["message"])
		if content == "" {
			return nil, fmt.Errorf("私聊消息不能为空")
		}
		userID := strconv.FormatInt(id, 10)
		target, err := h.snowlumaOpenSession(ctx, adapter, "", userID)
		if err != nil {
			return nil, err
		}
		action := "send_private_msg"
		params := map[string]any{"user_id": id, "message": []map[string]any{{"type": "text", "data": map[string]any{"text": content}}}}
		if adapter.ClientProfile().MsgActionStyle == snowluma.MsgActionStyleGeneric {
			action, params["message_type"] = "send_msg", "private"
		}
		response, err := adapter.CallToolAction(ctx, action, params)
		data, _ := response["data"].(map[string]any)
		return map[string]any{"content": "已向用户 " + userID + " 发送私聊消息。请确认宿主适配器策略允许该私聊的入站消息。",
			"user_id": userID, "stream_id": target["stream_id"], "session": target["stream"], "message_id": coerceToolStringArg(data["message_id"])}, err
	case "recall_message", "react_emoji":
		id, err := strconv.ParseInt(coerceToolStringArg(args["message_id"]), 10, 64)
		if err != nil || id == 0 {
			return nil, fmt.Errorf("message_id 必须是非零整数")
		}
		idText := strconv.FormatInt(id, 10)
		if name == "recall_message" {
			_, err := adapter.CallToolAction(ctx, "delete_msg", map[string]any{"message_id": id})
			return map[string]any{"content": "已撤回消息 " + idText + "。", "message_id": idText}, err
		}
		if execution.GroupID == "" && (execution.IsGroupChat == nil || !*execution.IsGroupChat) {
			return nil, fmt.Errorf("表情表态仅支持群聊")
		}
		emoji, err := positiveSnowlumaID(args["emoji_id"], "emoji_id")
		if err != nil {
			return nil, err
		}
		_, err = adapter.CallToolAction(ctx, "set_msg_emoji_like", map[string]any{"message_id": id, "emoji_id": emoji, "set": true})
		emojiName := onebot.QQFaceName(int(emoji))
		label := firstNonEmptyText(emojiName, "表情"+strconv.FormatInt(emoji, 10))
		return map[string]any{"content": fmt.Sprintf("已对消息 %s 贴上[%s]表情。", idText, label),
			"message_id": idText, "emoji_id": emoji, "emoji_name": emojiName}, err
	}
	id := coerceToolStringArg(args["msg_id"])
	row, err := h.snowlumaLookup(ctx, session, id)
	if err != nil {
		return nil, err
	}
	userID := snowlumaMessageUser(row)
	display := firstNonEmptyText(row.UserCardname, row.UserNickname, userID)
	if name == "get_qq_by_msg_id" {
		return map[string]any{"content": fmt.Sprintf("消息 %s 的发送者是 %s，QQ 号为 %s。", id, display, userID),
			"msg_id": id, "user_id": userID, "qq": userID, "display_name": display,
			"user_nickname": row.UserNickname, "user_cardname": row.UserCardname, "platform": row.Platform,
			"session_id": row.SessionID, "group_id": row.GroupID, "group_name": row.GroupName}, nil
	}
	user, err := positiveSnowlumaID(userID, "user_id")
	if err != nil {
		return nil, err
	}
	if row.GroupID == "" && name == "mute" {
		return nil, fmt.Errorf("禁言仅支持群聊，当前会话缺少群号")
	}
	params := map[string]any{"user_id": user}
	if row.GroupID != "" {
		group, err := positiveSnowlumaID(row.GroupID, "group_id")
		if err != nil {
			return nil, err
		}
		params["group_id"] = group
	}
	if name == "send_poke" {
		_, err := adapter.CallToolAction(ctx, "send_poke", params)
		return map[string]any{"content": "已向 " + display + " 发送戳一戳。", "user_id": userID, "group_id": row.GroupID, "msg_id": id}, err
	}
	mute := adapter.Settings().Mute
	if len(mute.AllowedGroups) != 0 && !snowlumaConfiguredID(mute.AllowedGroups, row.GroupID) {
		return nil, fmt.Errorf("群 %s 不在禁言白名单内", row.GroupID)
	}
	if snowlumaConfiguredID(mute.AdminUsers, userID) {
		return nil, fmt.Errorf("用户 %s 在禁言保护名单中，无法被禁言", display)
	}
	duration, err := positiveSnowlumaID(args["duration"], "duration")
	if err != nil {
		return nil, err
	}
	duration = min(max(duration, int64(mute.MinDuration)), int64(mute.MaxDuration))
	member, _ := adapter.CallToolAction(ctx, "get_group_member_info", map[string]any{"group_id": params["group_id"], "user_id": user, "no_cache": true})
	info, _ := member["data"].(map[string]any)
	if info["role"] == "owner" || info["role"] == "admin" {
		return nil, fmt.Errorf("%s 是群主或管理员，不能被禁言", display)
	}
	params["duration"] = duration
	_, err = adapter.CallToolAction(ctx, "set_group_ban", params)
	return map[string]any{"content": fmt.Sprintf("已禁言 %s，时长 %d 秒。", display, duration),
		"group_id": row.GroupID, "user_id": userID, "duration": duration, "reason": coerceToolStringArg(args["reason"])}, err
}

func snowlumaConfiguredID(ids []string, target string) bool {
	for _, id := range ids {
		if id = strings.TrimSpace(id); id == target || strings.HasSuffix(id, ":"+target) {
			return true
		}
	}
	return false
}

func positiveSnowlumaID(value any, field string) (int64, error) {
	if f, ok := value.(float64); ok && (f != math.Trunc(f) || f >= math.MaxInt64 || f <= math.MinInt64) {
		return 0, fmt.Errorf("%s 必须是正整数", field)
	}
	id, err := strconv.ParseInt(coerceToolStringArg(value), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%s 必须是正整数", field)
	}
	return id, nil
}

func (h *Host) snowlumaLookup(ctx context.Context, session, id string) (*memory.MessageLog, error) {
	h.mu.RLock()
	lookup := h.nativeMessageLookup
	h.mu.RUnlock()
	if lookup == nil {
		return nil, fmt.Errorf("消息存储未就绪")
	}
	if id == "" || session == "" {
		return nil, fmt.Errorf("缺少目标消息 ID 或当前聊天流")
	}
	row, err := lookup(ctx, session, id)
	if err != nil {
		return nil, err
	}
	if row == nil || row.SessionID != session {
		return nil, fmt.Errorf("未找到当前聊天流中的消息 %s", id)
	}
	return row, nil
}

func snowlumaMessageUser(row *memory.MessageLog) string {
	if row.ExternalUserID != "" {
		return row.ExternalUserID
	}
	if row.UserID == 0 {
		return ""
	}
	return strconv.FormatInt(row.UserID, 10)
}

func (h *Host) snowlumaCapability(ctx context.Context, name string, args map[string]any) (map[string]any, error) {
	result, err := h.InvokeCapability(ctx, snowluma.PluginID, name, args)
	if err != nil {
		return nil, err
	}
	data, _ := result.(map[string]any)
	if data["success"] != true {
		return nil, fmt.Errorf("%s", firstNonEmptyText(coerceToolStringArg(data["error"]), "QQ 适配器操作失败"))
	}
	return data, nil
}

func (h *Host) snowlumaOpenSession(ctx context.Context, adapter *snowluma.Adapter, group, user string) (map[string]any, error) {
	if !adapter.Runtime().Connected() || !adapter.Runtime().RoutingEnabled() {
		return nil, fmt.Errorf("无法确认当前连接的机器人身份")
	}
	kind := "private"
	if group != "" {
		kind = "group"
	}
	return h.snowlumaCapability(ctx, capabilities.CapChatOpenSession, map[string]any{
		"chat_type": kind, "group_id": group, "user_id": user, "platform": snowluma.PlatformQQ,
		"account_id": adapter.Runtime().AccountID(), "scope": adapter.Runtime().Scope(),
	})
}

func (h *Host) snowlumaStreams(ctx context.Context) (map[string]any, error) {
	data, err := h.snowlumaCapability(ctx, capabilities.CapChatGetAllStreams, map[string]any{"platform": snowluma.PlatformQQ})
	if err != nil {
		return nil, err
	}
	streams, _ := data["streams"].([]map[string]any)
	entries := make([]map[string]any, 0, len(streams))
	lines := make([]string, 0, len(streams))
	for _, stream := range streams {
		group, user := coerceToolStringArg(stream["group_id"]), coerceToolStringArg(stream["user_id"])
		if group == "" && user == "" {
			continue
		}
		kind, label := "private", "私聊"
		display := firstNonEmptyText(coerceToolStringArg(stream["user_cardname"]), coerceToolStringArg(stream["user_nickname"]), "QQ "+user) + "的私聊"
		detail := "QQ " + user
		if stream["is_group_session"] == true {
			kind, label, detail = "group", "群聊", "群号 "+group
			display = firstNonEmptyText(coerceToolStringArg(stream["group_name"]), "群 "+group)
		}
		entries = append(entries, map[string]any{"display_name": display, "chat_type": kind, "group_id": group,
			"user_id": user, "stream_id": firstNonEmptyText(coerceToolStringArg(stream["stream_id"]), coerceToolStringArg(stream["session_id"]))})
		lines = append(lines, fmt.Sprintf("%d. [%s] %s（%s）", len(entries), label, display, detail))
	}
	content := "当前没有活跃的聊天流。"
	if len(entries) > 0 {
		content = fmt.Sprintf("当前活跃聊天流共 %d 个：\n%s", len(entries), strings.Join(lines, "\n"))
	}
	return map[string]any{"content": content, "streams": entries, "count": len(entries)}, nil
}

func (h *Host) snowlumaForward(ctx context.Context, adapter *snowluma.Adapter, session string, args map[string]any) (map[string]any, error) {
	ids, idsOK := args["message_ids"].([]any)
	pictures, picturesOK := args["attach_pic"].([]any)
	if (!idsOK && args["message_ids"] != nil) || (!picturesOK && args["attach_pic"] != nil) {
		return nil, fmt.Errorf("message_ids 和 attach_pic 必须是数组")
	}
	group, user := coerceToolStringArg(args["target_group_id"]), coerceToolStringArg(args["target_user_id"])
	if (group == "") == (user == "") {
		return nil, fmt.Errorf("target_group_id 与 target_user_id 必须二选一")
	}
	unique := make(map[string]bool)
	messageIDs := make([]string, 0, len(ids))
	for _, raw := range ids {
		if id := coerceToolStringArg(raw); id != "" && !unique[id] {
			messageIDs = append(messageIDs, id)
			unique[id] = true
		}
	}
	count := len(messageIDs) + len(pictures)
	if count < 1 || count > 50 || session == "" {
		return nil, fmt.Errorf("转发需要当前聊天流和 1–50 个消息或图片节点")
	}
	nodes := make([]any, 0, count)
	for _, id := range messageIDs {
		row, err := h.snowlumaLookup(ctx, session, id)
		if err != nil {
			return nil, err
		}
		content, err := snowlumaForwardContent(row)
		if err != nil {
			return nil, err
		}
		if snowlumaMessageUser(row) == "" {
			return nil, fmt.Errorf("消息 %s 缺少发送者信息", id)
		}
		nodes = append(nodes, map[string]any{"message_id": id, "user_id": snowlumaMessageUser(row),
			"user_nickname": row.UserNickname, "user_cardname": row.UserCardname, "content": content})
	}
	if len(pictures) > 0 {
		login, err := adapter.CallToolAction(ctx, "get_login_info", nil)
		info, _ := login["data"].(map[string]any)
		botID, botName := coerceToolStringArg(info["user_id"]), coerceToolStringArg(info["nickname"])
		if err != nil || botID == "" || botID != adapter.Runtime().AccountID() || botName == "" {
			return nil, fmt.Errorf("无法确认当前连接的机器人身份与昵称")
		}
		for _, item := range pictures {
			picture, ok := item.(map[string]any)
			id, mediaIndex := coerceToolStringArg(picture["msg_id"]), coerceToolStringArg(picture["media_index"])
			index, valid := strictInt(picture["index"], 0)
			if asFloat, ok := picture["index"].(float64); ok && asFloat == math.Trunc(asFloat) && asFloat >= 0 && asFloat < math.MaxInt {
				index, valid = int(asFloat), true
			}
			if !ok || (id == "") == (mediaIndex == "") || !valid || index < 0 {
				return nil, fmt.Errorf("图片引用必须包含 msg_id 或 media_index，以及非负整数 index")
			}
			source := firstNonEmptyText(id, mediaIndex)
			data, err := h.snowlumaCapability(ctx, capabilities.CapMaisakaContextResolveImage, map[string]any{"stream_id": session, "source_id": source, "index": index})
			image, _ := data["image"].(map[string]any)
			binary, _ := image["binary_data_base64"].(string)
			if err != nil || binary == "" {
				return nil, fmt.Errorf("无法读取上下文图片: %s index=%d", source, index)
			}
			nodes = append(nodes, map[string]any{"user_id": botID, "user_nickname": botName, "content": []any{
				map[string]any{"type": "image", "data": "", "binary_data_base64": binary},
			}})
		}
	}
	target, err := h.snowlumaOpenSession(ctx, adapter, group, user)
	if err != nil {
		return nil, err
	}
	if _, err := h.snowlumaCapability(ctx, capabilities.CapSendForward, map[string]any{
		"stream_id": target["stream_id"], "messages": nodes, "storage_message": true, "sync_to_maisaka_history": true,
	}); err != nil {
		return nil, err
	}
	label := "群 " + group
	if user != "" {
		label = "用户 " + user + " 的私聊"
	}
	return map[string]any{"content": fmt.Sprintf("已把 %d 条消息打包成合并转发发送到%s。", count, label),
		"target_group_id": group, "target_user_id": user, "count": count}, nil
}

func snowlumaForwardContent(row *memory.MessageLog) ([]map[string]any, error) {
	var content []map[string]any
	if len(row.RawContent) == 0 || msgpack.Unmarshal(row.RawContent, &content) != nil || len(content) == 0 {
		return nil, fmt.Errorf("消息 %d 缺少转发内容", row.MessageID)
	}
	for _, segment := range content {
		if segment["type"] != "image" && segment["type"] != "emoji" {
			continue
		}
		if coerceToolStringArg(segment["binary_data_base64"]) != "" {
			continue
		}
		hash := coerceToolStringArg(segment["hash"])
		for _, ref := range row.MediaRefs {
			if hash == "" || ref.Hash != hash {
				continue
			}
			info, err := os.Stat(ref.Path)
			if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<20 {
				return nil, fmt.Errorf("无法读取消息 %d 的转发图片", row.MessageID)
			}
			raw, err := os.ReadFile(ref.Path)
			if err != nil {
				return nil, err
			}
			segment["binary_data_base64"] = base64.StdEncoding.EncodeToString(raw)
			break
		}
	}
	return content, nil
}
