package snowluma

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"MaiGo/internal/platform_io/drivers/onebot"
	"github.com/google/uuid"
)

// NoticeAllowed 按 notice 白名单判断是否注入 Host
func NoticeAllowed(settings Settings, noticeType, subType string) bool {
	if !settings.Notice.Enabled {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(noticeType))
	sub := strings.ToLower(strings.TrimSpace(subType))
	switch key {
	case "notify":
		switch sub {
		case "poke":
			return settings.Notice.EnablePoke
		case "group_name":
			return settings.Notice.EnableGroupName
		default:
			return false
		}
	case "friend_recall":
		return settings.Notice.EnableFriendRecall
	case "group_recall":
		return settings.Notice.EnableGroupRecall
	case "group_ban":
		return settings.Notice.EnableGroupBan
	case "group_msg_emoji_like":
		return settings.Notice.EnableGroupMsgEmojiLike
	case "group_upload":
		return settings.Notice.EnableGroupUpload
	case "group_increase":
		return settings.Notice.EnableGroupIncrease
	case "group_decrease":
		return settings.Notice.EnableGroupDecrease
	case "group_admin":
		return settings.Notice.EnableGroupAdmin
	case "essence":
		return settings.Notice.EnableEssence
	case "group_name":
		return settings.Notice.EnableGroupName
	default:
		return false
	}
}

func (r *Router) buildNotice(ctx context.Context, payload map[string]any, account string) (map[string]any, string) {
	kind, sub := asString(payload["notice_type"]), asString(payload["sub_type"])
	group := asString(payload["group_id"])
	actor := firstNonEmpty(asString(payload["operator_id"]), asString(payload["user_id"]))
	if actor == "0" || asBool(payload["is_natural_lift"], false) {
		actor = ""
	}
	users := make(map[string]map[string]any)
	userInfo := func(id string) map[string]any {
		if user, exists := users[id]; exists {
			return user
		}
		var detail map[string]any
		if r.query != nil && id != "" && id != "0" {
			if group != "" {
				detail, _ = r.query.GetGroupMemberInfo(ctx, group, id, false)
			} else {
				detail, _ = r.query.GetStrangerInfo(ctx, id, false)
			}
		}
		user := map[string]any{"user_id": id, "user_nickname": firstNonEmpty(asString(detail["nickname"]), id), "user_cardname": nilIfEmpty(asString(detail["card"]))}
		users[id] = user
		return user
	}
	display := func(id, fallback string) string {
		user := userInfo(id)
		return firstNonEmpty(asString(user["user_cardname"]), asString(user["user_nickname"]), fallback)
	}
	body := renderNoticeText(payload, kind, sub, group, account, display)
	if body == "" {
		return nil, ""
	}
	config := map[string]any{"napcat_notice_type": kind, "napcat_notice_sub_type": sub, "napcat_notice_payload": payload}
	info := map[string]any{"user_info": userInfo(actor), "additional_config": config}
	if group != "" {
		config["platform_io_target_group_id"] = group
		var detail map[string]any
		if r.query != nil {
			detail, _ = r.query.GetGroupInfo(ctx, group, false)
		}
		info["group_info"] = map[string]any{"group_id": group, "group_name": firstNonEmpty(asString(detail["group_name"]), group)}
	} else if actor != "" {
		config["platform_io_target_user_id"] = actor
	}
	segments := []any{buildTextSegment(body)}
	if file := asMap(payload["file"]); file != nil && kind == "group_upload" {
		segments = append(segments, map[string]any{"type": "file", "data": inboundFileData(file)})
	}
	stamp := asFloat(payload["time"], float64(time.Now().UnixMicro())/1e6)
	key, _ := json.Marshal(payload)
	prefix := "notice:" + kind
	if sub != "" {
		prefix += ":" + sub
	}
	return map[string]any{
		"platform": PlatformQQ, "account_id": account, "scope": nilIfEmpty(r.runtime.Scope()),
		"message_id": "qq-notice-" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		"timestamp":  strconv.FormatFloat(stamp, 'f', -1, 64), "message_info": info, "raw_message": segments,
		"is_notify": true, "processed_plain_text": body, "display_message": body,
	}, fmt.Sprintf("%s:%x", prefix, sha1.Sum(key))
}

func renderNoticeText(payload map[string]any, kind, sub, group, account string, display func(string, string) string) string {
	userID, operatorID := asString(payload["user_id"]), asString(payload["operator_id"])
	user := func() string { return display(userID, "QQ用户") }
	operator := func() string { return display(operatorID, "QQ用户") }
	messageID := asString(payload["message_id"])
	suffix := ""
	if messageID != "" {
		suffix = "（消息ID:" + messageID + "）"
	}
	switch kind {
	case "friend_recall":
		return "[事件-好友撤回] " + user() + " 撤回了一条消息" + suffix
	case "group_recall":
		from, target := operator(), user()
		if from != target {
			return "[事件-群消息撤回] " + from + " 撤回了 " + target + " 的消息" + suffix
		}
		return "[事件-群消息撤回] " + from + " 撤回了一条消息" + suffix
	case "notify", "group_name":
		if sub == "group_name" || kind == "group_name" {
			return "[事件-群名变更] 群名称变更为 " + firstNonEmpty(asString(payload["name_new"]), asString(payload["group_name"]), "未知名称")
		}
		if userID == account && account != "" {
			return ""
		}
		target := asString(payload["target_id"])
		if group == "" {
			body := user() + " 发起了戳一戳"
			if target != "" {
				body += " -> " + target
			}
			return body
		}
		rawInfo := segmentItems(payload["raw_info"])
		action, extra := "戳了戳", ""
		if len(rawInfo) > 2 {
			action = firstNonEmpty(asString(asMap(rawInfo[2])["txt"]), action)
		}
		if len(rawInfo) > 4 {
			extra = asString(asMap(rawInfo[4])["txt"])
		}
		return user() + action + display(target, "麦麦") + extra + "（这是QQ的一个功能，用于提及某人，但没那么明显）"
	case "group_upload":
		file := asMap(payload["file"])
		name := firstNonEmpty(asString(file["name"]), asString(file["file"]), "未知文件")
		size := firstNonEmpty(asString(file["size"]), asString(file["file_size"]))
		if size != "" {
			name += "，大小 " + size
		}
		return "[事件-群文件上传] " + user() + " 上传了文件 " + name
	case "group_increase":
		if firstNonEmpty(sub, asString(payload["increase_type"])) == "invite" {
			return "[事件-群成员增加] " + user() + " 被邀请入群"
		}
		return "[事件-群成员增加] " + user() + " 加入了群聊"
	case "group_decrease":
		switch sub {
		case "kick_me":
			return "[事件-群成员减少] 麦麦被移出了群聊"
		case "kick":
			return "[事件-群成员减少] " + user() + " 被 " + operator() + " 移出了群聊"
		}
		return "[事件-群成员减少] " + user() + " 离开了群聊"
	case "group_admin":
		if sub == "set" {
			return "[事件-群管理员变动] " + user() + " 被设为管理员"
		}
		return "[事件-群管理员变动] " + user() + " 被取消管理员"
	case "group_ban":
		if sub == "ban" {
			if userID == "" || userID == "0" {
				return "[事件-群禁言] " + operator() + " 开启了全员禁言"
			}
			body := "[事件-群禁言] " + operator() + " 禁言了 " + user()
			if duration := asString(payload["duration"]); duration != "" {
				body += "，时长 " + duration + " 秒"
			}
			return body
		}
		if sub == "whole_lift_ban" {
			if asBool(payload["is_natural_lift"], false) {
				return "群全体禁言已自然解除"
			}
			return "[事件-群禁言] " + operator() + " 解除了全员禁言"
		}
		if sub == "lift_ban" {
			if asBool(payload["is_natural_lift"], false) {
				return "用户 " + user() + " 的禁言已自然解除"
			}
			return "[事件-群禁言] " + operator() + " 解除了 " + user() + " 的禁言"
		}
	case "essence":
		sender := display(asString(payload["sender_id"]), "QQ用户")
		switch sub {
		case "add":
			return "[事件-精华消息] " + operator() + " 将 " + sender + " 的消息设为精华" + suffix
		case "delete":
			return "[事件-精华消息] " + operator() + " 移除了 " + sender + " 的精华消息" + suffix
		}
		return "[事件-精华消息] 精华消息发生变动" + suffix
	case "group_msg_emoji_like":
		var likes []string
		for _, raw := range segmentItems(payload["likes"]) {
			like := asMap(raw)
			if like == nil {
				continue
			}
			id := asString(like["emoji_id"])
			name := "未知表情" + id
			if n, err := strconv.Atoi(id); err == nil {
				name = firstNonEmpty(onebot.QQFaceName(n), name)
			}
			name = "[" + name + "]"
			if count := asInt(like["count"], 1); count > 1 {
				name += "x" + strconv.Itoa(count)
			}
			likes = append(likes, name)
		}
		return "[事件-群消息表情回应] " + user() + " 对消息(ID:" + firstNonEmpty(messageID, "未知") + ")表达了 " + firstNonEmpty(strings.Join(likes, "、"), "未知表情")
	}
	return "[notice] " + strings.TrimSuffix(kind+"."+sub, ".")
}
