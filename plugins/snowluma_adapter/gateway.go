package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"MaiGo/internal/platform_io"
	"MaiGo/internal/plugin_runtime/capabilities"
	"MaiGo/plugins/sdk"
	"MaiGo/plugins/snowluma_adapter/driver"
)

type gatewaySink struct{ host sdk.Context }

func (s gatewaySink) ReceiveGatewayMessage(ctx context.Context, request capabilities.PluginGatewayInboundRequest, message map[string]any) (bool, map[string]any, error) {
	host := s.host
	host.Context = ctx
	return host.RouteMessage(message, sdk.RouteMessageOptions{
		GatewayName: request.GatewayName, ExternalMessageID: request.ExternalMessageID, DedupeKey: request.DedupeKey,
	})
}

func updateGateway(host sdk.Context, ctx context.Context, ready bool, account, scope, profile string) error {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	host.Context = callCtx
	_, err := host.UpdateMessageGatewayState(map[string]any{
		"gateway_name": snowluma.GatewayName, "ready": ready, "platform": snowluma.PlatformQQ,
		"account_id": account, "scope": scope, "metadata": map[string]any{"protocol": profile, "plugin_type": "adapter"},
	})
	return err
}

func (r *adapterRuntime) send(ctx *sdk.Context, args map[string]any) (any, error) {
	adapter := r.current()
	if adapter == nil {
		return nil, fmt.Errorf("OneBot 适配器未启动")
	}
	message, _ := args["message"].(map[string]any)
	route, _ := args["route"].(map[string]any)
	key := platformio.RouteKey{Platform: valueString(route["platform"]), AccountID: valueString(route["account_id"]), Scope: valueString(route["scope"])}
	out := platformio.OutboundMessageEnvelope{
		InternalMessageID: valueString(message["message_id"]), RouteKey: key,
		ChatType: platformio.ChatType(valueString(message["chat_type"])), TargetID: valueString(message["target_id"]),
		PlainText: valueString(message["processed_plain_text"]), SessionID: valueString(message["session_id"]),
		ReplyToMessageID: valueString(message["reply_to_message_id"]), ExternalReplyToMessageID: valueString(message["external_reply_to_message_id"]),
	}
	for _, raw := range objectList(message["raw_message"]) {
		segment, err := gatewaySegment(raw)
		if err != nil {
			return nil, err
		}
		out.Segments = append(out.Segments, segment)
	}
	receipt, err := adapter.Send(ctx, out, key)
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": receipt.Status == platformio.DeliveryStatusSent, "error": receipt.Error,
		"external_message_id": receipt.ExternalMessageID, "metadata": receipt.Metadata}, nil
}

func gatewaySegment(raw map[string]any) (platformio.Segment, error) {
	segment := platformio.Segment{Kind: platformio.SegmentKind(valueString(raw["type"])), Data: raw["data"],
		Text: valueString(raw["text"]), AtUserID: valueString(raw["at_user_id"]), URL: valueString(raw["url"]), Extra: map[string]string{}}
	if extra, ok := raw["extra"].(map[string]any); ok {
		for key, value := range extra {
			segment.Extra[key] = valueString(value)
		}
	}
	if value := valueString(raw["binary_data_base64"]); value != "" {
		segment.Extra["binary_data_base64"] = value
	}
	data, _ := segment.Data.(map[string]any)
	switch segment.Kind {
	case platformio.SegmentText:
		if text, ok := segment.Data.(string); ok {
			segment.Text = text
		}
	case platformio.SegmentImage, platformio.SegmentEmoji, platformio.SegmentVoice, platformio.SegmentRecord, platformio.SegmentVideo:
		if value := valueString(segment.Data); segment.URL == "" && strings.Contains(value, "://") {
			segment.URL = value
		}
	case platformio.SegmentFile:
		segment.URL = firstText(segment.URL, valueString(data["url"]))
	case platformio.SegmentForward:
		var err error
		segment.ForwardNodes, err = platformio.ForwardNodesFromPluginMessages(objectList(segment.Data), gatewaySegment)
		return segment, err
	}
	return segment, nil
}

func objectList(raw any) []map[string]any {
	if direct, ok := raw.([]map[string]any); ok {
		return direct
	}
	items, _ := raw.([]any)
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if row, ok := item.(map[string]any); ok {
			result = append(result, row)
		}
	}
	return result
}

func valueString(value any) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func firstText(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
