package main

import (
	"fmt"

	"MaiGo/plugins/sdk"
	"MaiGo/plugins/snowluma_adapter/driver"
)

func (r *adapterRuntime) widgets(ctx *sdk.Context, action string) (map[string]any, error) {
	settings, err := snowluma.ParseSettings(ctx.Config)
	if err != nil {
		return nil, err
	}
	if action == "reconnect" {
		if !settings.Plugin.Enabled || r.current() == nil {
			return nil, fmt.Errorf("请先启用适配器")
		}
		if err := r.configure(ctx); err != nil {
			return nil, err
		}
	} else if action != "" {
		return nil, fmt.Errorf("未知配置页操作: %s", action)
	}
	text, tone := "未连接，请检查连接配置，并在 SnowLuma / NapCat 客户端完成登录", "neutral"
	if adapter := r.current(); adapter != nil {
		if account := adapter.Runtime().AccountID(); account != "" {
			text, tone = "已连接：QQ "+account, "success"
		}
	}
	return map[string]any{
		"widgets": []any{
			map[string]any{"id": "connection", "kind": "status", "label": "QQ 连接器状态", "confirmation": nil},
			map[string]any{"id": "reconnect", "kind": "action", "label": "重新连接", "confirmation": nil},
		},
		"states": map[string]any{
			"connection": map[string]any{"text": text, "tone": tone, "visible": true, "disabled": false, "image": nil, "expires_at": nil},
			"reconnect":  map[string]any{"text": "", "tone": "neutral", "visible": true, "disabled": !settings.Plugin.Enabled, "image": nil, "expires_at": nil},
		},
	}, nil
}
