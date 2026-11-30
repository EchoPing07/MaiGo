package snowluma

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"MaiGo/internal/platform_io"
	"MaiGo/internal/plugin_runtime/capabilities"
	"MaiGo/internal/plugin_runtime/protocol"
)

// HostHooks 适配器与 Host 的交互面
type HostHooks struct {
	Inbound            InboundSink
	APIs               LocalAPIBinder
	ReportGatewayState func(ctx context.Context, state *RuntimeState) error
	RegisterDriver     func(ctx context.Context, adapter platformio.Adapter) error
	ResolveFile        platformio.PluginFileResolver
	BanStatePath       string
	ReportStatusBadges func([]any) error
}

// Adapter 进程内 SnowLuma/OneBot 适配器
type Adapter struct {
	platformio.BaseAdapter
	mu          sync.Mutex
	lifecycle   sync.Mutex
	routingMu   sync.Mutex
	badgeExpiry float64
	desc        platformio.DriverDescriptor
	settings    Settings
	runtime     *RuntimeState
	profile     *ProfileState
	transport   *Transport
	actions     *ActionService
	query       *QueryService
	router      *Router
	hostHooks   *HostHooks
	started     bool
	cancel      context.CancelFunc
}

// NewAdapter 构造适配器；enabled=false 时 Start 不拨号
func NewAdapter(settings Settings, hooks *HostHooks) *Adapter {
	scope := settings.Client.ConnectionID
	desc := platformio.BuildNativeAdapterDescriptor(
		PluginID,
		GatewayName,
		PlatformQQ,
		"",
		scope,
		map[string]any{
			"route_type": RouteTypeDuplex,
			"protocol":   settings.Client.ClientType,
		},
	)
	runtime := NewRuntimeState()
	profile := NewProfileState(InitialProfileForConfig(settings.Client.ClientType))
	adapter := &Adapter{
		BaseAdapter: platformio.NewBaseAdapter(desc),
		desc:        desc,
		settings:    settings,
		runtime:     runtime,
		profile:     profile,
		hostHooks:   hooks,
	}
	var sink InboundSink
	if hooks != nil {
		sink = hooks.Inbound
	}
	adapter.transport = NewTransport(adapter.onConnectionOpened, adapter.onConnectionClosed, adapter.onPayload)
	adapter.transport.Configure(settings.Client, profile)
	adapter.actions = NewActionService(adapter.transport, profile)
	adapter.query = NewQueryService(adapter.actions)
	adapter.router = NewRouter(settings, runtime, profile, adapter.query, sink)
	if hooks != nil {
		adapter.router.bans.path = hooks.BanStatePath
	}
	return adapter
}

// Descriptor 返回可变驱动描述
func (a *Adapter) Descriptor() platformio.DriverDescriptor {
	if a == nil {
		return platformio.DriverDescriptor{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.desc
}

// Start 仅在 enabled=true 时拨号
func (a *Adapter) Start(ctx context.Context) error {
	if a == nil {
		return fmt.Errorf("snowluma adapter 为空")
	}
	a.lifecycle.Lock()
	defer a.lifecycle.Unlock()
	if a.started {
		return nil
	}
	if !a.settings.Plugin.Enabled {
		return nil
	}
	a.router.bans.load()
	runCtx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.started = true
	setActiveAdapter(a)
	if a.hostHooks != nil && a.hostHooks.APIs != nil {
		RegisterLocalAPIs(a.hostHooks.APIs, a)
	}
	if err := a.transport.Start(runCtx); err != nil {
		cancel()
		return err
	}
	go a.watchIdentityMode(runCtx)
	return nil
}

// Stop 停止连接并清 identity
func (a *Adapter) Stop(ctx context.Context) error {
	if a == nil {
		return nil
	}
	a.lifecycle.Lock()
	defer a.lifecycle.Unlock()
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	if a.transport != nil {
		if err := a.transport.Stop(ctx); err != nil {
			return err
		}
	}
	if a.router != nil {
		a.router.ClearIdentity()
	}
	if a.runtime != nil {
		a.runtime.MarkDisconnected()
	}
	if a.hostHooks != nil && a.hostHooks.APIs != nil {
		a.hostHooks.APIs.RemoveAPIsByPlugin(PluginID)
	}
	clearActiveAdapter(a)
	a.started = false
	return nil
}

// Send 独立出站，不走 PluginPlatformDriver
func (a *Adapter) Send(ctx context.Context, outbound platformio.OutboundMessageEnvelope, routeKey platformio.RouteKey) (platformio.DeliveryReceipt, error) {
	receipt := platformio.DeliveryReceipt{
		InternalMessageID: outbound.InternalMessageID,
		RouteKey:          routeKey,
		Status:            platformio.DeliveryStatusPending,
		DriverID:          a.Descriptor().DriverID,
		DriverKind:        platformio.DriverKindPlugin,
	}
	if a == nil || a.actions == nil || !a.runtime.Connected() {
		receipt.Status = platformio.DeliveryStatusFailed
		receipt.Error = "适配器未启动"
		return receipt, fmt.Errorf("%s", receipt.Error)
	}
	account, scope := a.runtime.AccountID(), a.runtime.Scope()
	if (routeKey.Platform != "" && routeKey.Platform != PlatformQQ) ||
		(routeKey.AccountID != "" && routeKey.AccountID != account) ||
		(routeKey.Scope != "" && routeKey.Scope != scope) {
		receipt.Status, receipt.Error = platformio.DeliveryStatusFailed, "出站消息的路由身份与 OneBot 网关不一致"
		return receipt, fmt.Errorf("%s", receipt.Error)
	}
	if a.runtime != nil && !a.runtime.RoutingEnabled() {
		receipt.Status = platformio.DeliveryStatusDropped
		receipt.Error = "identity_only 模式已暂停聊天路由"
		return receipt, nil
	}
	profile := a.profile.Profile()
	outbound.Segments = slices.Clone(outbound.Segments)
	for index, segment := range outbound.Segments {
		if segment.Kind != platformio.SegmentFile {
			continue
		}
		fileRef := firstNonEmpty(asString(asMap(segment.Data)["file_ref"]), segment.Extra["file_ref"])
		if fileRef == "" || mediaReference(segment, asMap(segment.Data)) != "" {
			continue
		}
		if profile.ClientType == OneBotV11Profile.ClientType {
			receipt.Status, receipt.Error = platformio.DeliveryStatusFailed, "OneBot v11 标准模式不支持文件上传"
			return receipt, fmt.Errorf("%s", receipt.Error)
		}
		if a.hostHooks == nil || a.hostHooks.ResolveFile == nil {
			receipt.Status, receipt.Error = platformio.DeliveryStatusFailed, "出站附件缺少宿主下载地址"
			return receipt, fmt.Errorf("%s", receipt.Error)
		}
		address, err := a.hostHooks.ResolveFile(ctx, fileRef, outbound.SessionID)
		if err != nil {
			receipt.Status, receipt.Error = platformio.DeliveryStatusFailed, err.Error()
			return receipt, err
		}
		segment.URL = address
		outbound.Segments[index] = segment
	}
	actions, err := buildOutboundActions(ctx, profile, outbound, account)
	if err != nil {
		receipt.Status = platformio.DeliveryStatusFailed
		receipt.Error = err.Error()
		return receipt, err
	}
	a.applyOutboundConversions(ctx, actions)
	for index, action := range actions {
		resp, err := a.actions.Call(ctx, action.name, action.params)
		if err != nil {
			if index > 0 {
				err = fmt.Errorf("已发送 %d 段后失败: %w", index, err)
			}
			receipt.Status, receipt.Error = platformio.DeliveryStatusFailed, err.Error()
			return receipt, err
		}
		if data := asMap(resp["data"]); receipt.ExternalMessageID == "" && data != nil {
			receipt.ExternalMessageID = asString(data["message_id"])
		}
	}
	receipt.Status = platformio.DeliveryStatusSent
	return receipt, nil
}

func (a *Adapter) applyOutboundConversions(ctx context.Context, actions []outboundAction) {
	var members []map[string]any
	queriedMembers := false
	for _, action := range actions {
		segments, ok := action.params["message"].([]map[string]any)
		if !ok || (action.name != "send_msg" && action.name != "send_group_msg" && action.name != "send_private_msg") {
			continue
		}
		if a.settings.Plugin.EnableTextFaceConversion {
			segments = convertTextFaces(segments)
		}
		if group := asString(action.params["group_id"]); group != "" {
			if a.settings.Plugin.EnableTextAtConversion && slices.ContainsFunc(segments, func(segment map[string]any) bool {
				return segment["type"] == "text" && strings.Contains(rawString(asMap(segment["data"])["text"]), "@")
			}) {
				if !queriedMembers {
					members, _ = a.query.GetGroupMemberList(ctx, group, false)
					queriedMembers = true
				}
				segments = convertTextMentions(segments, members)
			}
			segments = mergeAdjacentMentions(segments)
		}
		action.params["message"] = segments
	}
}

func (a *Adapter) watchIdentityMode(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := a.syncIdentityMode(ctx); err != nil && ctx.Err() == nil {
				zap.L().Warn("OneBot 身份查询路由同步失败", zap.Error(err))
			}
		}
	}
}

func (a *Adapter) onConnectionOpened(ctx context.Context) error {
	if a == nil {
		return nil
	}
	resp, err := a.actions.Call(ctx, "get_login_info", map[string]any{})
	if err != nil {
		return err
	}
	data := asMap(resp["data"])
	accountID := ""
	if data != nil {
		accountID = asString(data["user_id"])
	}
	if accountID == "" {
		return fmt.Errorf("get_login_info 缺少 user_id")
	}
	if err := a.probeAndApplyProfile(ctx); err != nil {
		zap.L().Warn("SnowLuma 客户端画像探测失败，沿用配置画像", zap.Error(err))
		if a.runtime.DetectedProtocol() == "" {
			a.runtime.SetDetectedProtocol(a.profile.Profile().ClientType)
		}
	}
	scope := a.settings.Client.ConnectionID
	a.runtime.MarkConnected(accountID, scope, a.runtime.DetectedProtocol())
	a.mu.Lock()
	a.desc = platformio.BuildNativeAdapterDescriptor(
		PluginID, GatewayName, PlatformQQ, accountID, scope,
		map[string]any{"route_type": RouteTypeDuplex, "protocol": a.runtime.DetectedProtocol()},
	)
	a.mu.Unlock()
	if a.hostHooks != nil && a.hostHooks.RegisterDriver != nil {
		if err := a.hostHooks.RegisterDriver(ctx, a); err != nil {
			return err
		}
	}
	if a.hostHooks != nil && a.hostHooks.ReportGatewayState != nil {
		if err := a.hostHooks.ReportGatewayState(ctx, a.runtime); err != nil {
			return err
		}
	}
	go a.router.watchBans(ctx)
	return nil
}

func (a *Adapter) onConnectionClosed(ctx context.Context) error {
	_ = ctx
	if a == nil {
		return nil
	}
	a.routingMu.Lock()
	defer a.routingMu.Unlock()
	if a.router != nil {
		a.router.ClearIdentity()
	}
	if a.runtime != nil {
		a.runtime.MarkDisconnected()
	}
	if err := a.reportIdentityBadge(""); err != nil {
		zap.L().Warn("清除 OneBot 身份查询运行标记失败", zap.Error(err))
	}
	if a.hostHooks != nil && a.hostHooks.ReportGatewayState != nil {
		_ = a.hostHooks.ReportGatewayState(context.Background(), a.runtime)
	}
	return nil
}

func (a *Adapter) onPayload(ctx context.Context, payload map[string]any) error {
	if a == nil || a.router == nil {
		return nil
	}
	if asString(payload["post_type"]) == "meta_event" && asString(payload["meta_event_type"]) == "heartbeat" {
		return a.applyPeerHeartbeat(ctx, payload)
	}
	if a.runtime.AccountID() == "" && a.Descriptor().AccountID != "" {
		return nil
	}
	return a.router.HandlePayload(ctx, payload)
}

func (a *Adapter) applyPeerHeartbeat(ctx context.Context, payload map[string]any) error {
	a.routingMu.Lock()
	defer a.routingMu.Unlock()
	desc := a.Descriptor()
	if ctx.Err() != nil || desc.AccountID == "" || asString(payload["self_id"]) != desc.AccountID {
		return nil
	}
	status := asMap(payload["status"])
	online := asBool(status["online"], false) &&
		(a.profile.Profile().ClientType == SnowLumaProfile.ClientType || asBool(status["good"], false))
	if a.runtime.Connected() == online {
		return nil
	}
	if online {
		a.runtime.MarkConnected(desc.AccountID, desc.Scope, asString(desc.Metadata["protocol"]))
		a.runtime.SetRoutingEnabled(!a.router.IdentityOnlyLease().Active(desc.AccountID))
	} else {
		a.runtime.MarkDisconnected()
	}
	if a.hostHooks != nil && a.hostHooks.ReportGatewayState != nil {
		return a.hostHooks.ReportGatewayState(ctx, a.runtime)
	}
	return nil
}

func (a *Adapter) probeAndApplyProfile(ctx context.Context) error {
	resp, err := a.transport.CallAction(ctx, "get_version_info", map[string]any{})
	if err != nil {
		return err
	}
	data := asMap(resp["data"])
	if data == nil {
		return fmt.Errorf("get_version_info 缺少 data")
	}
	appName := firstNonEmpty(asString(data["app_name"]), asString(data["app"]))
	detected := DetectClientTypeFromAppName(appName)
	declared := a.settings.Client.ClientType
	if declared != "auto" {
		if detected != "" && detected != declared {
			zap.L().Warn("配置 client_type 与对端不一致",
				zap.String("declared", declared), zap.String("detected", detected), zap.String("app_name", appName))
		}
		if profile, ok := ProfileByType(declared); ok {
			a.profile.Update(profile)
			a.runtime.SetDetectedProtocol(profile.ClientType)
			return nil
		}
	}
	if detected == "" {
		a.profile.Update(OneBotV11Profile)
		a.runtime.SetDetectedProtocol(OneBotV11Profile.ClientType)
		return nil
	}
	if profile, ok := ProfileByType(detected); ok {
		a.profile.Update(profile)
		a.runtime.SetDetectedProtocol(profile.ClientType)
	}
	return nil
}

func (a *Adapter) Runtime() *RuntimeState { return a.runtime }

func (a *Adapter) Settings() Settings { return a.settings }

func (a *Adapter) ClientProfile() ClientProfile { return a.profile.Profile() }

func (a *Adapter) CallToolAction(ctx context.Context, action string, params map[string]any) (map[string]any, error) {
	if !a.runtime.Connected() || !a.runtime.RoutingEnabled() {
		return nil, ErrNotConnected
	}
	return a.actions.Call(ctx, action, params)
}

func (a *Adapter) Dialed() bool {
	if a == nil || a.transport == nil {
		return false
	}
	return a.transport.Dialed()
}

var _ = protocol.MessageGatewayStateUpdatePayload{}
var _ = capabilities.PluginGatewayInboundRequest{}
