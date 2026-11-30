package snowluma

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"MaiGo/internal/plugin_runtime/capabilities"

	"go.uber.org/zap"
)

// InboundSink 入站投递面：只允许 ReceiveGatewayMessage
type InboundSink interface {
	ReceiveGatewayMessage(ctx context.Context, request capabilities.PluginGatewayInboundRequest, message map[string]any) (bool, map[string]any, error)
}

// Router 事件分派：identity 闸门 + 聊天/notice 入站
type Router struct {
	settings     Settings
	filters      *MessageFilters
	observations *IdentityObservations
	lease        *IdentityOnlyLease
	runtime      *RuntimeState
	profile      *ProfileState
	query        *QueryService
	sink         InboundSink
	bans         banTracker
	mu           sync.Mutex
	botMembers   map[[2]string]bool
	groupNames   map[string]string
}

func NewRouter(settings Settings, runtime *RuntimeState, profile *ProfileState, query *QueryService, sink InboundSink) *Router {
	return &Router{
		settings:     settings,
		filters:      NewMessageFilters(settings),
		observations: NewIdentityObservations(),
		lease:        NewIdentityOnlyLease(),
		runtime:      runtime,
		profile:      profile,
		query:        query,
		sink:         sink,
		bans:         banTracker{records: make(map[string]banRecord)},
		botMembers:   make(map[[2]string]bool),
		groupNames:   make(map[string]string),
	}
}

func (r *Router) IdentityObservations() *IdentityObservations {
	if r == nil {
		return NewIdentityObservations()
	}
	return r.observations
}

func (r *Router) IdentityOnlyLease() *IdentityOnlyLease {
	if r == nil {
		return NewIdentityOnlyLease()
	}
	return r.lease
}

func (r *Router) ClearIdentity() {
	if r == nil {
		return
	}
	r.observations.Clear()
	r.lease.Clear()
	r.mu.Lock()
	clear(r.botMembers)
	clear(r.groupNames)
	r.mu.Unlock()
}

func (r *Router) HandlePayload(ctx context.Context, payload map[string]any) error {
	if r == nil || payload == nil {
		return nil
	}
	postType := strings.ToLower(asString(payload["post_type"]))
	switch postType {
	case "meta_event":
		return nil
	case "message":
		return r.handleMessage(ctx, payload)
	case "notice":
		return r.handleNotice(ctx, payload)
	default:
		if postType != "request" && payload["message"] != nil && r.profile.Profile().ClientType == SnowLumaProfile.ClientType {
			return r.handleMessage(ctx, payload)
		}
		return nil
	}
}

func (r *Router) handleMessage(ctx context.Context, payload map[string]any) error {
	accountID := r.runtime.AccountID()
	if accountID == "" {
		accountID = asString(payload["self_id"])
	}
	scope := r.runtime.Scope()
	clientType := r.profile.Profile().ClientType
	identityOnly := r.lease.Active(accountID)
	if ctx.Err() != nil || firstNonEmpty(asString(payload["user_id"]), asString(asMap(payload["sender"])["user_id"])) == "" {
		return nil
	}
	message := normalizeInboundMessage(payload, accountID, scope, clientType != SnowLumaProfile.ClientType)
	if message == nil {
		return nil
	}
	userID := asString(message["user_id"])
	isSelf := userID != "" && userID == accountID
	identityOnly = identityOnly || r.lease.Active(accountID)
	if !identityOnly {
		if r.filters.dropSender(userID, isSelf) {
			return nil
		}
		if r.settings.Filters.BanQQBot && r.isOfficialBot(ctx, payload, asString(message["group_id"]), userID) {
			return nil
		}
	}
	if !identityOnly {
		r.resolveInboundImages(ctx, message)
		r.resolveInboundForwards(ctx, message)
		r.enrichInbound(ctx, message)
	}
	if ctx.Err() != nil {
		return nil
	}
	identityOnly = identityOnly || r.lease.Active(accountID)
	if !identityOnly {
		if drop, reason := r.filters.dropText(asString(message["content"])); drop {
			if r.settings.Filters.RegexFilterShowDropped {
				zap.L().Warn("OneBot 正则过滤丢弃消息", zap.String("reason", reason), zap.String("text", asString(message["content"])))
			}
			return nil
		}
	}
	switch payload["time"].(type) {
	case int, int64, float64:
		r.observations.Observe(message)
	}
	if identityOnly || !r.runtime.RoutingEnabled() {
		return nil
	}
	return r.deliver(ctx, message)
}

func (r *Router) enrichInbound(ctx context.Context, message map[string]any) {
	info := asMap(message["message_info"])
	config := asMap(info["additional_config"])
	config["client_type"] = r.profile.Profile().ClientType
	group := asMap(info["group_info"])
	if r.query != nil && group != nil && asString(group["group_name"]) == "" {
		id := asString(group["group_id"])
		r.mu.Lock()
		name := r.groupNames[id]
		r.mu.Unlock()
		if name == "" {
			detail, _ := r.query.GetGroupInfo(ctx, id, false)
			name = asString(detail["group_name"])
		}
		group["group_name"] = firstNonEmpty(name, id)
	}
	if id, name := asString(group["group_id"]), asString(group["group_name"]); id != "" && name != "" && id != name {
		r.mu.Lock()
		r.groupNames[id] = name
		r.mu.Unlock()
	}
	segments := segmentItems(message["raw_message"])
	resolved := make([]any, 0, len(segments))
	for _, raw := range segments {
		segment := asMap(raw)
		switch segment["type"] {
		case "face":
			segment = buildTextSegment(faceDescription(asString(asMap(segment["data"])["id"]), r.settings.Plugin.QQFaceParseMode))
		case "json":
			parts := inboundCard(ctx, asMap(segment["data"]), config)
			if len(parts) > 1 {
				message["is_picture"] = true
			}
			resolved = append(resolved, parts...)
			continue
		case "voice":
			segment = r.resolveInboundVoice(ctx, segment)
		case "reply":
			if r.query == nil {
				continue
			}
			id := asString(segment["data"])
			detail, _ := r.query.GetMessageDetail(ctx, id)
			if detail == nil {
				continue
			}
			sender := asMap(detail["sender"])
			content := detail["message"]
			if text, ok := content.(string); ok && r.profile.Profile().ClientType != SnowLumaProfile.ClientType {
				content, _ = parseCQMessage(text)
			}
			parts, _, _, _ := convertInboundSegments(content, detail["raw_message"], "")
			data := map[string]any{
				"target_message_id":              id,
				"target_message_sender_id":       nilIfEmpty(firstNonEmpty(asString(detail["user_id"]), asString(sender["user_id"]))),
				"target_message_sender_nickname": nilIfEmpty(asString(sender["nickname"])),
				"target_message_sender_cardname": nilIfEmpty(asString(sender["card"])),
			}
			if len(parts) > 0 {
				data["target_message_content"] = buildPlainText(parts)
			}
			segment["data"] = data
		}
		resolved = append(resolved, segment)
	}
	message["raw_message"] = resolved
	plain := buildPlainText(resolved)
	message["content"], message["display_message"], message["processed_plain_text"] = plain, plain, plain
}

func (r *Router) isOfficialBot(ctx context.Context, payload map[string]any, groupID, userID string) bool {
	if groupID == "" {
		return false
	}
	key := [2]string{groupID, userID}
	r.mu.Lock()
	bot, cached := r.botMembers[key]
	r.mu.Unlock()
	if cached {
		return bot
	}
	var detail map[string]any
	if r.query != nil {
		detail, _ = r.query.GetGroupMemberInfo(ctx, groupID, userID, true)
	}
	if value, exists := detail["is_robot"]; exists {
		bot = asBool(value, false)
	} else {
		sender := asMap(payload["sender"])
		for _, raw := range []any{payload["sub_type"], payload["message_sub_type"], sender["role"], sender["user_type"]} {
			switch strings.ToLower(asString(raw)) {
			case "qq_bot", "official_bot", "bot", "guild":
				bot = true
			}
		}
		title := strings.ToLower(firstNonEmpty(asString(sender["title"]), asString(sender["card"]), asString(sender["nickname"])))
		bot = bot || strings.Contains(title, "官方机器人") || strings.Contains(title, "qq bot")
	}
	r.mu.Lock()
	r.botMembers[key] = bot
	r.mu.Unlock()
	return bot
}

func (r *Router) handleNotice(ctx context.Context, payload map[string]any) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.bans.record(payload)
	noticeType := asString(payload["notice_type"])
	subType := asString(payload["sub_type"])
	if !NoticeAllowed(r.settings, noticeType, subType) {
		return nil
	}
	accountID := r.runtime.AccountID()
	if accountID == "" {
		accountID = asString(payload["self_id"])
	}
	if r.lease.Active(accountID) || !r.runtime.RoutingEnabled() {
		return nil
	}
	for _, key := range []string{"user_id", "operator_id", "target_id"} {
		if _, banned := r.filters.banUsers[asString(payload[key])]; banned {
			return nil
		}
	}
	message, dedupeKey := r.buildNotice(ctx, payload, accountID)
	if message == nil || ctx.Err() != nil || r.lease.Active(accountID) {
		return nil
	}
	return r.deliverEvent(ctx, message, asString(payload["message_id"]), dedupeKey)
}

func (r *Router) deliver(ctx context.Context, message map[string]any) error {
	id := asString(message["message_id"])
	return r.deliverEvent(ctx, message, id, id)
}

func (r *Router) deliverEvent(ctx context.Context, message map[string]any, externalID, dedupeKey string) error {
	if r.sink == nil {
		return fmt.Errorf("入站端口未接线")
	}
	request := capabilities.PluginGatewayInboundRequest{
		PluginID:          PluginID,
		GatewayName:       GatewayName,
		DriverID:          platformioDriverID(),
		Platform:          PlatformQQ,
		AccountID:         asString(message["account_id"]),
		Scope:             asString(message["scope"]),
		ExternalMessageID: externalID,
		DedupeKey:         dedupeKey,
	}
	_, _, err := r.sink.ReceiveGatewayMessage(ctx, request, message)
	return err
}

func platformioDriverID() string {
	return "gateway:" + PluginID + ":" + GatewayName
}
