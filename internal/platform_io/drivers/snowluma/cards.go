package snowluma

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"maps"
	"slices"
	"strings"

	"MaiGo/internal/platform_io"
)

func inboundCard(ctx context.Context, data, config map[string]any) []any {
	card, err := platformio.DecodeWireObject([]byte(rawString(data["data"])))
	if err != nil || card == nil {
		return []any{buildTextSegment("[json]")}
	}
	app, meta := asString(card["app"]), asMap(card["meta"])
	var text, jump string
	var previews []string
	switch app {
	case "com.tencent.mannounce":
		summary := asMap(meta["mannounce"])
		title, body := asString(summary["title"]), asString(summary["text"])
		if asInt(summary["encode"], 0) == 1 {
			title, body = decodeAnnouncement(title), decodeAnnouncement(body)
		}
		switch {
		case title != "" && body != "":
			text = "[" + title + "]：" + body
		case title != "":
			text = "[" + title + "]"
		default:
			text = firstNonEmpty(body, "[群公告]")
		}
	case "com.tencent.music.lua", "com.tencent.structmsg":
		part := asMap(meta["music"])
		singer := firstNonEmpty(asString(part["desc"]), asString(part["singer"]))
		if singer != "" {
			singer = "- " + singer
		}
		text = strings.TrimSpace(strings.Join(slices.DeleteFunc([]string{
			"[" + firstNonEmpty(asString(part["tag"]), "音乐分享") + "]", asString(part["title"]), singer,
		}, func(s string) bool { return s == "" }), " "))
		jump = firstNonEmpty(asString(part["jumpUrl"]), asString(part["musicUrl"]), asString(part["url"]))
	case "com.tencent.miniapp_01":
		if config != nil {
			cards, _ := config["platform_card_payloads"].([]any)
			config["platform_card_payloads"] = append(cards, map[string]any{"type": "miniapp_card", "app": app, "payload": card})
		}
		part := asMap(meta["detail_1"])
		text = taggedCardText("小程序", asString(part["title"]), asString(part["desc"]))
		previews = append(previews, asString(part["preview"]))
		jump = cardJumpURL(part)
		if jump == "" {
			for _, key := range slices.Sorted(maps.Keys(meta)) {
				if jump = cardJumpURL(asMap(meta[key])); jump != "" {
					break
				}
			}
		}
	case "com.tencent.giftmall.giftark":
		part := asMap(meta["giftark"])
		text = taggedCardText("赠送礼物: "+firstNonEmpty(asString(part["title"]), "礼物"), asString(part["desc"]), "")
	case "com.tencent.contact.lua", "com.tencent.troopsharecard":
		label := "推荐联系人"
		if app == "com.tencent.troopsharecard" {
			label = "推荐群聊"
		}
		part := asMap(meta["contact"])
		text = taggedCardText(firstNonEmpty(asString(part["tag"]), label), firstNonEmpty(asString(part["nickname"]), "未知对象"), "")
	case "com.tencent.tuwen.lua", "com.tencent.feed.lua", "com.tencent.template.qqfavorite.share", "com.tencent.miniapp.lua":
		key, label, tagKey, descKey, previewKey := "news", "图文分享", "tag", "desc", "preview"
		switch app {
		case "com.tencent.feed.lua":
			key, label, tagKey, descKey, previewKey = "feed", "群相册", "tagName", "forwardMessage", "cover"
		case "com.tencent.template.qqfavorite.share":
			label = "QQ收藏"
		case "com.tencent.miniapp.lua":
			key, label, descKey = "miniapp", "QQ空间", ""
		}
		part := asMap(meta[key])
		tag := firstNonEmpty(asString(part[tagKey]), label)
		title := firstNonEmpty(asString(part["title"]), "未知标题")
		if app == "com.tencent.feed.lua" && asString(part["title"]) == "" {
			title = label
		}
		desc := strings.TrimSpace(strings.ReplaceAll(asString(part[descKey]), "[图片]", ""))
		if app == "com.tencent.template.qqfavorite.share" {
			title, desc = desc, ""
		} else if key != "miniapp" {
			title = strings.Trim(strings.Replace(title, tag, "", 1), "：: \t\r\n-—")
		}
		text = taggedCardText(tag, title, desc)
		jump = cardJumpURL(part)
		previews = append(previews, asString(part[previewKey]))
	case "com.tencent.map":
		part := asMap(meta["Location.Search"])
		name := firstNonEmpty(asString(part["name"]), "未知地点")
		if address := asString(part["address"]); address != "" {
			name = address + " · " + name
		}
		text = "[位置] " + name
	case "com.tencent.together":
		part := asMap(meta["invite"])
		text = taggedCardText(firstNonEmpty(asString(part["title"]), "一起听歌"), asString(part["summary"]), "")
	case "com.tencent.forum":
		part := asMap(meta["detail"])
		feed := asMap(part["feed"])
		title := "帖子"
		if items := segmentItems(asMap(feed["title"])["contents"]); len(items) > 0 {
			title = firstNonEmpty(asString(asMap(asMap(items[0])["text_content"])["text"]), title)
		}
		for _, item := range segmentItems(asMap(feed["contents"])["contents"]) {
			if id := asString(asMap(asMap(item)["emoji_content"])["id"]); id != "" {
				title += faceDescription(id, "description")
			}
		}
		text = "[频道帖子]"
		if name := asString(asMap(part["channel_info"])["guild_name"]); name != "" {
			text += " [" + name + "]"
		}
		text += firstNonEmpty(asString(asMap(part["poster"])["nick"]), "QQ用户") + ":" + title
		for _, item := range segmentItems(feed["images"]) {
			previews = append(previews, asString(asMap(item)["pic_url"]))
		}
	default:
		text = "[json:" + firstNonEmpty(asString(card["prompt"]), asString(meta["prompt"]), app, "json") + "]"
	}
	if jump != "" {
		text += " 链接: " + jump
	}
	segments := []any{buildTextSegment(text)}
	for _, preview := range previews {
		if !strings.HasPrefix(preview, "https://") && !strings.HasPrefix(preview, "http://") {
			continue
		}
		if image := readInboundImage(ctx, preview); len(image) != 0 {
			segments = append(segments, map[string]any{"type": "image", "data": "",
				"hash": fmt.Sprintf("%x", sha256.Sum256(image)), "binary_data_base64": base64.StdEncoding.EncodeToString(image)})
		}
	}
	return segments
}

func taggedCardText(tag, title, description string) string {
	if title != "" && description != "" {
		return "[" + tag + "] " + title + "：" + description
	}
	return strings.TrimSpace("[" + tag + "] " + firstNonEmpty(title, description))
}

func cardJumpURL(data map[string]any) string {
	return firstNonEmpty(asString(data["jumpUrl"]), asString(data["qqdocurl"]), asString(data["url"]), asString(data["musicUrl"]))
}

func decodeAnnouncement(text string) string {
	if decoded, err := base64.StdEncoding.DecodeString(text); err == nil {
		return strings.ToValidUTF8(string(decoded), "")
	}
	return text
}
