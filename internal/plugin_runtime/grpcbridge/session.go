package grpcbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"MaiGo/internal/plugin_runtime/host"
	"MaiGo/internal/plugin_runtime/protocol"
)

const (
	bridgeWriteQueueSize = 256
	bridgeWorkerLimit    = 64
	bridgeDefaultTimeout = int64(30000)
)

// bridgeSession 承载一条双向帧连接，负责多路复用、反向调用与断线清理。
type bridgeSession struct {
	server *Server
	conn   net.Conn
	reader *bufio.Reader
	writer *bufio.Writer

	ctx       context.Context
	cancel    context.CancelFunc
	writeCh   chan *HostToBridgeFrame
	done      chan struct{}
	closeOnce sync.Once

	pendingMu     sync.Mutex
	pending       map[uint64]chan *BridgeResponse
	nextRequestID atomic.Uint64

	pluginsMu sync.RWMutex
	plugins   map[string]struct{}

	readyFlag         atomic.Bool
	bridgeID          string
	mode              string
	sdkVersion        string
	supportsFileProxy bool
	discoveredPlugins []string
	lastSeenMS        atomic.Int64

	workers chan struct{}
	wg      sync.WaitGroup
}

func newBridgeSession(server *Server, conn net.Conn) *bridgeSession {
	ctx, cancel := context.WithCancel(context.Background())
	session := &bridgeSession{
		server:  server,
		conn:    conn,
		reader:  bufio.NewReaderSize(conn, 32*1024),
		writer:  bufio.NewWriterSize(conn, 32*1024),
		ctx:     ctx,
		cancel:  cancel,
		writeCh: make(chan *HostToBridgeFrame, bridgeWriteQueueSize),
		done:    make(chan struct{}),
		pending: make(map[uint64]chan *BridgeResponse),
		plugins: make(map[string]struct{}),
		workers: make(chan struct{}, bridgeWorkerLimit),
	}
	// Host 主动发起的请求 ID 从高位起，避开 Bridge 自身上行请求编号。
	session.nextRequestID.Store(1 << 32)
	return session
}

func (sess *bridgeSession) run() error {
	writerErr := make(chan error, 1)
	go func() { writerErr <- sess.writeLoop() }()

	recvErr := sess.recvLoop()
	message := "Bridge 连接已断开"
	if recvErr != nil {
		if errors.Is(recvErr, io.EOF) {
			message = "Bridge 连接已关闭"
		} else {
			message = recvErr.Error()
		}
	}
	// 接收循环结束都视为意外断线；正常关停由 Server.Stop 主动调用 close 标记。
	sess.close(message, false)
	<-writerErr
	return recvErr
}

func (sess *bridgeSession) writeLoop() error {
	for {
		select {
		case <-sess.done:
			return nil
		case frame := <-sess.writeCh:
			if err := writeBridgeFrame(sess.writer, frame); err != nil {
				return err
			}
			for draining := true; draining; {
				select {
				case <-sess.done:
					return nil
				case next := <-sess.writeCh:
					if err := writeBridgeFrame(sess.writer, next); err != nil {
						return err
					}
				default:
					draining = false
				}
			}
			if err := sess.writer.Flush(); err != nil {
				return err
			}
		}
	}
}

func (sess *bridgeSession) recvLoop() error {
	_ = sess.conn.SetReadDeadline(time.Now().Add(bridgeHelloTimeout))
	for {
		var frame BridgeToHostFrame
		if err := readBridgeFrame(sess.reader, &frame); err != nil {
			return err
		}
		sess.lastSeenMS.Store(time.Now().UnixMilli())
		if !sess.readyFlag.Load() {
			if err := sess.handleHello(&frame); err != nil {
				return err
			}
			_ = sess.conn.SetReadDeadline(time.Time{})
			continue
		}
		sess.handleFrame(&frame)
	}
}

func (sess *bridgeSession) handleHello(frame *BridgeToHostFrame) error {
	if frame.Kind != "hello" || frame.Hello == nil {
		return errors.New("首帧必须为 bridge.hello")
	}
	hello := frame.Hello
	if !tokenMatches(sess.server.token, strings.TrimSpace(hello.SessionToken)) {
		return errors.New("bridge.hello 会话令牌无效")
	}
	sess.readyFlag.Store(true)
	sess.bridgeID = hello.BridgeID
	sess.sdkVersion = hello.SDKVersion
	sess.pluginsMu.Lock()
	sess.mode = hello.Mode
	sess.supportsFileProxy = hello.SupportsFileProxy
	sess.discoveredPlugins = append([]string(nil), hello.DiscoveredPluginIDs...)
	sess.pluginsMu.Unlock()
	payload, _ := encodeJSON(map[string]any{
		"accepted":     true,
		"host_version": protocol.ProtocolVersion,
		"session_id":   sess.bridgeID,
	})
	return sess.enqueue(&HostToBridgeFrame{
		RequestID:   frame.RequestID,
		TimestampMS: time.Now().UnixMilli(),
		Kind:        "response",
		Response:    &HostResponse{OK: true, JSONPayload: payload},
	})
}

func (sess *bridgeSession) handleFrame(frame *BridgeToHostFrame) {
	switch frame.Kind {
	case "response":
		sess.resolveResponse(frame.RequestID, frame.Response)
	case "heartbeat":
		// lastSeenMS 已在 recvLoop 更新
	case "log_batch":
		if frame.LogBatch != nil {
			pluginID := frame.PluginID
			event := frame.LogBatch
			sess.spawn(func() { sess.handleLogBatch(pluginID, event) })
		}
	case "plugin_status":
		if frame.PluginStatus != nil {
			pluginID := frame.PluginID
			event := frame.PluginStatus
			sess.spawn(func() { sess.handlePluginStatus(pluginID, event) })
		}
	default:
		req := frame
		sess.spawn(func() { sess.handleRequest(req) })
	}
}

func (sess *bridgeSession) spawn(task func()) {
	sess.wg.Add(1)
	go func() {
		defer sess.wg.Done()
		select {
		case sess.workers <- struct{}{}:
			defer func() { <-sess.workers }()
		case <-sess.done:
			return
		}
		task()
	}()
}

func (sess *bridgeSession) handleRequest(frame *BridgeToHostFrame) {
	response := sess.dispatchRequest(frame)
	if response == nil {
		return
	}
	_ = sess.enqueue(&HostToBridgeFrame{
		RequestID:   frame.RequestID,
		PluginID:    frame.PluginID,
		TimestampMS: time.Now().UnixMilli(),
		Kind:        "response",
		Response:    response,
	})
}

func (sess *bridgeSession) dispatchRequest(frame *BridgeToHostFrame) *HostResponse {
	ctx, cancel := sess.requestContext(frame.TimeoutMS)
	defer cancel()
	pluginID := strings.TrimSpace(frame.PluginID)

	switch frame.Kind {
	case "cap_call":
		if frame.CapCall == nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "缺少 cap_call 负载")
		}
		args, err := decodeJSONObject(frame.CapCall.Args)
		if err != nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "能力调用参数非法")
		}
		result, err := sess.server.runtimeHost.ExecuteCapabilityCall(ctx, pluginID, frame.CapCall.Capability, args)
		if err != nil {
			return hostErrorResponse(err)
		}
		return successResponse(map[string]any{"success": true, "result": result})
	case "route_message":
		if frame.RouteMessage == nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "缺少 route_message 负载")
		}
		req, err := decodeRouteMessage(frame.RouteMessage.Payload)
		if err != nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "消息路由参数非法")
		}
		accepted, routeKey, err := sess.server.runtimeHost.RouteMessage(ctx, pluginID, req)
		if err != nil {
			return hostErrorResponse(err)
		}
		return successResponse(map[string]any{"accepted": accepted, "route_key": routeKey})
	case "gateway_state_update":
		if frame.GatewayStateUpdate == nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "缺少 gateway_state_update 负载")
		}
		req, err := decodeGatewayStateUpdate(frame.GatewayStateUpdate.Payload)
		if err != nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "消息网关状态非法")
		}
		state, routeKey, err := sess.server.runtimeHost.UpdateMessageGatewayStateContext(ctx, pluginID, req)
		if err != nil {
			return hostErrorResponse(err)
		}
		return successResponse(map[string]any{"accepted": true, "ready": state.Ready, "route_key": routeKey})
	case "register_plugin":
		if frame.RegisterPlugin == nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "缺少 register_plugin 负载")
		}
		reg, err := decodeRegisterPlugin(frame.RegisterPlugin.Registration)
		if err != nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "插件注册声明非法")
		}
		if strings.TrimSpace(reg.PluginID) == "" {
			reg.PluginID = pluginID
		}
		payload, err := sess.server.runtimeHost.RegisterPluginDeclaration(ctx, host.RunnerGroupThirdParty, reg)
		if err != nil {
			return hostErrorResponse(err)
		}
		sess.addPlugin(reg.PluginID)
		return successResponse(payload)
	case "unregister_plugin":
		if pluginID == "" {
			return errorResponse(protocol.ErrorCodeBadPayload, "plugin_id 不能为空")
		}
		reason := ""
		if frame.UnregisterPlugin != nil {
			reason = frame.UnregisterPlugin.Reason
		}
		payload, err := sess.server.runtimeHost.UnregisterPluginDeclaration(pluginID, reason)
		if err != nil {
			return hostErrorResponse(err)
		}
		sess.removePlugin(pluginID)
		return successResponse(payload)
	case "bootstrap_plugin":
		if frame.BootstrapPlugin == nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "缺少 bootstrap_plugin 负载")
		}
		capabilities := frame.BootstrapPlugin.CapabilitiesRequired
		if len(capabilities) > 0 {
			sess.server.runtimeHost.Authorization().RegisterPlugin(pluginID, capabilities)
		} else {
			sess.server.runtimeHost.Authorization().Revoke(pluginID)
		}
		return successResponse(map[string]any{"accepted": true, "plugin_id": pluginID})
	default:
		return errorResponse(protocol.ErrorCodeMethodNotAllowed, "Bridge 上行帧类型不受支持")
	}
}

func (sess *bridgeSession) handleLogBatch(pluginID string, event *LogBatchEvent) {
	entries, err := decodeLogEntries(event.Entries)
	if err != nil {
		zap.L().Warn("Bridge 日志批次解析失败", zap.String("plugin_id", pluginID), zap.Error(err))
		return
	}
	sess.server.runtimeHost.HandleRunnerLogs(pluginID, entries)
}

func (sess *bridgeSession) handlePluginStatus(pluginID string, event *PluginStatusEvent) {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return
	}
	sess.server.runtimeHost.MarkPluginRuntimeStatus(pluginID, event.Status, event.Reason)
}

func (sess *bridgeSession) requestContext(timeoutMS int64) (context.Context, context.CancelFunc) {
	if timeoutMS <= 0 {
		timeoutMS = bridgeDefaultTimeout
	}
	return context.WithTimeout(sess.ctx, time.Duration(timeoutMS)*time.Millisecond)
}

func (sess *bridgeSession) sendRequest(ctx context.Context, method, pluginID string, payload map[string]any, timeoutMS int64) (protocol.Envelope, error) {
	if timeoutMS <= 0 {
		timeoutMS = bridgeDefaultTimeout
	}
	requestID := sess.nextRequestID.Add(1)
	frame, err := frameForMethod(requestID, method, pluginID, payload, timeoutMS)
	if err != nil {
		return protocol.Envelope{}, err
	}
	ch := make(chan *BridgeResponse, 1)
	sess.pendingMu.Lock()
	sess.pending[requestID] = ch
	sess.pendingMu.Unlock()
	defer func() {
		sess.pendingMu.Lock()
		delete(sess.pending, requestID)
		sess.pendingMu.Unlock()
	}()

	if err := sess.enqueue(frame); err != nil {
		return protocol.Envelope{}, err
	}
	timer := time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case response := <-ch:
		return envelopeFromResponse(requestID, method, pluginID, response)
	case <-ctx.Done():
		sess.sendCancel(requestID)
		return protocol.Envelope{}, ctx.Err()
	case <-timer.C:
		sess.sendCancel(requestID)
		return protocol.Envelope{}, fmt.Errorf("请求 %s 超时 (%dms)", method, timeoutMS)
	case <-sess.done:
		return protocol.Envelope{}, fmt.Errorf("插件 %s 的 Bridge 会话已断开", pluginID)
	}
}

func (sess *bridgeSession) sendCancel(targetRequestID uint64) {
	_ = sess.enqueue(&HostToBridgeFrame{
		TimestampMS: time.Now().UnixMilli(),
		Kind:        "cancel",
		Cancel:      &CancelRequest{TargetRequestID: targetRequestID},
	})
}

func (sess *bridgeSession) enqueue(frame *HostToBridgeFrame) error {
	select {
	case sess.writeCh <- frame:
		return nil
	case <-sess.done:
		return errors.New("Bridge 会话已断开")
	}
}

func (sess *bridgeSession) resolveResponse(requestID uint64, response *BridgeResponse) {
	if response == nil {
		return
	}
	sess.pendingMu.Lock()
	ch := sess.pending[requestID]
	sess.pendingMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- response:
	default:
	}
}

func (sess *bridgeSession) close(message string, normal bool) {
	sess.closeOnce.Do(func() {
		close(sess.done)
		sess.cancel()
		_ = sess.conn.Close()
		sess.failPending(message)
		sess.server.cleanupSession(sess, normal, message)
		sess.wg.Wait()
	})
}

func (sess *bridgeSession) failPending(message string) {
	sess.pendingMu.Lock()
	defer sess.pendingMu.Unlock()
	for requestID, ch := range sess.pending {
		response := &BridgeResponse{
			OK:    false,
			Error: &RPCError{Code: string(protocol.ErrorCodePluginCrashed), Message: message},
		}
		select {
		case ch <- response:
		default:
		}
		delete(sess.pending, requestID)
	}
}

func (sess *bridgeSession) isReady() bool {
	return sess != nil && sess.readyFlag.Load()
}

func (sess *bridgeSession) ownsPlugin(pluginID string) bool {
	sess.pluginsMu.RLock()
	defer sess.pluginsMu.RUnlock()
	_, ok := sess.plugins[pluginID]
	return ok
}

func (sess *bridgeSession) addPlugin(pluginID string) {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return
	}
	sess.pluginsMu.Lock()
	sess.plugins[pluginID] = struct{}{}
	sess.pluginsMu.Unlock()
	if sess.server != nil {
		sess.server.bindPluginSession(pluginID, sess)
	}
}

func (sess *bridgeSession) removePlugin(pluginID string) {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return
	}
	sess.pluginsMu.Lock()
	delete(sess.plugins, pluginID)
	sess.pluginsMu.Unlock()
	if sess.server != nil {
		sess.server.unbindPluginSession(pluginID, sess)
	}
}

// proxyInfo 返回 hello 声明的文件代理能力与是否远程模式。
func (sess *bridgeSession) proxyInfo() (supportsFileProxy, remote bool) {
	sess.pluginsMu.RLock()
	defer sess.pluginsMu.RUnlock()
	return sess.supportsFileProxy, sess.mode == string(ModeRemote)
}

func (sess *bridgeSession) pluginIDs() []string {
	sess.pluginsMu.RLock()
	defer sess.pluginsMu.RUnlock()
	out := make([]string, 0, len(sess.plugins))
	for pluginID := range sess.plugins {
		out = append(out, pluginID)
	}
	return out
}

func successResponse(payload map[string]any) *HostResponse {
	raw, err := encodeJSON(payload)
	if err != nil {
		return errorResponse(protocol.ErrorCodeUnknown, err.Error())
	}
	return &HostResponse{OK: true, JSONPayload: raw}
}

func errorResponse(code protocol.ErrorCode, message string) *HostResponse {
	return &HostResponse{
		OK:    false,
		Error: &RPCError{Code: string(code), Message: message},
	}
}

func hostErrorResponse(err error) *HostResponse {
	if err == nil {
		return &HostResponse{OK: true, JSONPayload: []byte("{}")}
	}
	var declared *host.DeclaredRPCError
	if errors.As(err, &declared) && declared != nil {
		return &HostResponse{OK: false, Error: &RPCError{
			Code:    string(declared.Code),
			Message: declared.Message,
			Details: marshalDetails(declared.Details),
		}}
	}
	var capability *host.CapabilityError
	if errors.As(err, &capability) && capability != nil {
		return &HostResponse{OK: false, Error: &RPCError{
			Code:    capability.Code,
			Message: capability.Message,
			Details: marshalDetails(capability.Details),
		}}
	}
	var gateway *host.GatewayRPCError
	if errors.As(err, &gateway) && gateway != nil {
		return &HostResponse{OK: false, Error: &RPCError{Code: gateway.Code, Message: gateway.Message}}
	}
	return errorResponse(protocol.ErrorCodeCapabilityFailed, err.Error())
}

func marshalDetails(details map[string]any) json.RawMessage {
	if len(details) == 0 {
		return nil
	}
	raw, err := bridgeJSON.Marshal(details)
	if err != nil {
		return nil
	}
	return raw
}

func envelopeFromResponse(requestID uint64, method, pluginID string, response *BridgeResponse) (protocol.Envelope, error) {
	envelope := protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		RequestID:       int64(requestID),
		MessageType:     protocol.MessageTypeResponse,
		Method:          method,
		PluginID:        pluginID,
		TimestampMS:     time.Now().UnixMilli(),
	}
	if response.OK {
		payload, err := decodeJSONObject(response.JSONPayload)
		if err != nil {
			return protocol.Envelope{}, fmt.Errorf("Bridge 响应负载解析失败: %w", err)
		}
		envelope.Payload = payload
		return envelope, nil
	}
	code := string(protocol.ErrorCodeCapabilityFailed)
	message := "Bridge 请求失败"
	var details map[string]any
	if response.Error != nil {
		if response.Error.Code != "" {
			code = response.Error.Code
		}
		if response.Error.Message != "" {
			message = response.Error.Message
		}
		details = decodeError(response.Error.Details)
	}
	if details == nil {
		details = map[string]any{}
	}
	envelope.Error = map[string]any{"code": code, "message": message, "details": details}
	return envelope, nil
}

// frameForMethod 把 Host 下行方法映射为强类型帧。
func frameForMethod(requestID uint64, method, pluginID string, payload map[string]any, timeoutMS int64) (*HostToBridgeFrame, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	frame := &HostToBridgeFrame{
		RequestID:   requestID,
		PluginID:    pluginID,
		TimeoutMS:   timeoutMS,
		TimestampMS: time.Now().UnixMilli(),
	}
	raw, err := encodeJSON(payload)
	if err != nil {
		return nil, err
	}
	lifecycle := func(action string) {
		frame.Kind = "lifecycle"
		frame.Lifecycle = &PluginLifecycleRequest{
			Action: action,
			Args:   raw,
		}
	}
	switch method {
	case protocol.MethodPluginDescribe:
		lifecycle("describe")
	case protocol.MethodPluginValidateConfig:
		lifecycle("validate_config")
	case protocol.MethodPluginInspectConfig:
		lifecycle("inspect_config")
	case protocol.MethodPluginActivate:
		lifecycle("activate")
	case protocol.MethodPluginDeactivate:
		lifecycle("deactivate")
	case protocol.MethodPluginReload:
		lifecycle("reload")
	case protocol.MethodPluginPrepareShutdown:
		lifecycle("prepare_shutdown")
	case protocol.MethodPluginShutdown, protocol.MethodBridgeShutdown:
		lifecycle("shutdown")
	case protocol.MethodPluginConfigUpdated:
		frame.Kind = "config_updated"
		frame.ConfigUpdated = &ConfigUpdatedRequest{
			ConfigScope:   textField(payload, "config_scope"),
			ConfigVersion: textField(payload, "config_version"),
			Config:        mustJSON(mapField(payload, "config_data")),
		}
	case protocol.MethodPluginConfigWidgets:
		frame.Kind = "config_widgets"
		frame.ConfigWidgets = &ConfigWidgetsRequest{
			ActionID: textField(payload, "action_id"),
			Args:     raw,
		}
	case protocol.MethodWebUIReloadDocuments:
		frame.Kind = "webui_reload"
		frame.WebUIReload = &WebUIReloadRequest{}
	case protocol.MethodPluginDesktopPetButtons:
		frame.Kind = "desktop_pet_buttons"
		frame.DesktopPetButtons = &DesktopPetButtonsRequest{
			ButtonID: textField(payload, "button_id"),
		}
	case protocol.MethodPluginInvokeLLMProvider:
		frame.Kind = "invoke_llm_provider"
		frame.InvokeLLMProvider = &InvokeLLMProviderRequest{
			ClientType: textField(payload, "client_type"),
			Operation:  textField(payload, "operation"),
			Request:    mustJSON(mapField(payload, "request")),
		}
	default:
		frame.Kind = "invoke_component"
		frame.InvokeComponent = &InvokeComponentRequest{
			Method:        method,
			ComponentName: textField(payload, "component_name"),
			Args:          mustJSON(mapField(payload, "args")),
		}
	}
	return frame, nil
}

func mustJSON(value any) json.RawMessage {
	raw, err := encodeJSON(value)
	if err != nil {
		return []byte("{}")
	}
	return raw
}
