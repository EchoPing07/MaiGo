package grpcbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "MaiGo/internal/plugin_runtime/grpcbridge/pb"
	"MaiGo/internal/plugin_runtime/host"
	"MaiGo/internal/plugin_runtime/protocol"
)

const (
	bridgeWriteQueueSize = 256
	bridgeWorkerLimit    = 64
	bridgeDefaultTimeout = int64(30000)
)

// bridgeSession 承载一条 Connect 双向流，负责多路复用、反向调用与断线清理。
type bridgeSession struct {
	server *Server
	stream pb.PluginBridgeService_ConnectServer

	writeCh   chan *pb.HostToBridgeFrame
	done      chan struct{}
	closeOnce sync.Once

	pendingMu     sync.Mutex
	pending       map[uint64]chan *pb.BridgeResponse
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

func newBridgeSession(server *Server, stream pb.PluginBridgeService_ConnectServer) *bridgeSession {
	session := &bridgeSession{
		server:  server,
		stream:  stream,
		writeCh: make(chan *pb.HostToBridgeFrame, bridgeWriteQueueSize),
		done:    make(chan struct{}),
		pending: make(map[uint64]chan *pb.BridgeResponse),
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
	code := codes.Unavailable
	message := "Bridge 连接已断开"
	if recvErr != nil {
		if errors.Is(recvErr, io.EOF) {
			message = "Bridge 连接已关闭"
		} else if stat, ok := status.FromError(recvErr); ok {
			code = stat.Code()
			message = stat.Message()
		} else {
			message = recvErr.Error()
		}
	}
	// 接收循环结束都视为意外断线；正常关停由 Server.Stop 主动调用 close 标记。
	sess.close(code, message, false)
	<-writerErr
	return recvErr
}

func (sess *bridgeSession) writeLoop() error {
	for {
		select {
		case <-sess.done:
			return nil
		case frame := <-sess.writeCh:
			if err := sess.stream.Send(frame); err != nil {
				return err
			}
		}
	}
}

func (sess *bridgeSession) recvLoop() error {
	for {
		frame, err := sess.stream.Recv()
		if err != nil {
			return err
		}
		sess.lastSeenMS.Store(time.Now().UnixMilli())
		if !sess.readyFlag.Load() {
			if err := sess.handleHello(frame); err != nil {
				return err
			}
			continue
		}
		sess.handleFrame(frame)
	}
}

func (sess *bridgeSession) handleHello(frame *pb.BridgeToHostFrame) error {
	hello := frame.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "首帧必须为 bridge.hello")
	}
	if !tokenMatches(sess.server.token, strings.TrimSpace(hello.GetSessionToken())) {
		return status.Error(codes.Unauthenticated, "bridge.hello 会话令牌无效")
	}
	sess.readyFlag.Store(true)
	sess.bridgeID = hello.GetBridgeId()
	sess.sdkVersion = hello.GetSdkVersion()
	sess.pluginsMu.Lock()
	sess.mode = hello.GetMode()
	sess.supportsFileProxy = hello.GetSupportsFileProxy()
	sess.discoveredPlugins = append([]string(nil), hello.GetDiscoveredPluginIds()...)
	sess.pluginsMu.Unlock()
	payload, _ := encodeJSON(map[string]any{
		"accepted":     true,
		"host_version": protocol.ProtocolVersion,
		"session_id":   sess.bridgeID,
	})
	sess.enqueue(&pb.HostToBridgeFrame{
		RequestId:   frame.GetRequestId(),
		TimestampMs: time.Now().UnixMilli(),
		Body:        &pb.HostToBridgeFrame_Response{Response: &pb.HostResponse{Ok: true, JsonPayload: payload}},
	})
	return nil
}

func (sess *bridgeSession) handleFrame(frame *pb.BridgeToHostFrame) {
	switch body := frame.Body.(type) {
	case *pb.BridgeToHostFrame_Response:
		sess.resolveResponse(frame.GetRequestId(), body.Response)
	case *pb.BridgeToHostFrame_Heartbeat:
		// lastSeenMS 已在 recvLoop 更新
	case *pb.BridgeToHostFrame_LogBatch:
		sess.spawn(func() { sess.handleLogBatch(frame.GetPluginId(), body.LogBatch) })
	case *pb.BridgeToHostFrame_PluginStatus:
		sess.spawn(func() { sess.handlePluginStatus(frame.GetPluginId(), body.PluginStatus) })
	default:
		sess.spawn(func() { sess.handleRequest(frame) })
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

func (sess *bridgeSession) handleRequest(frame *pb.BridgeToHostFrame) {
	response := sess.dispatchRequest(frame)
	if response == nil {
		return
	}
	sess.enqueue(&pb.HostToBridgeFrame{
		RequestId:   frame.GetRequestId(),
		PluginId:    frame.GetPluginId(),
		TimestampMs: time.Now().UnixMilli(),
		Body:        &pb.HostToBridgeFrame_Response{Response: response},
	})
}

func (sess *bridgeSession) dispatchRequest(frame *pb.BridgeToHostFrame) *pb.HostResponse {
	ctx, cancel := sess.requestContext(frame.GetTimeoutMs())
	defer cancel()
	pluginID := strings.TrimSpace(frame.GetPluginId())

	switch body := frame.Body.(type) {
	case *pb.BridgeToHostFrame_CapCall:
		args, err := decodeJSONObject(body.CapCall.GetArgsJson())
		if err != nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "能力调用参数非法")
		}
		result, err := sess.server.runtimeHost.ExecuteCapabilityCall(ctx, pluginID, body.CapCall.GetCapability(), args)
		if err != nil {
			return hostErrorResponse(err)
		}
		return successResponse(map[string]any{"success": true, "result": result})
	case *pb.BridgeToHostFrame_RouteMessage:
		req, err := decodeRouteMessage(body.RouteMessage.GetPayloadJson())
		if err != nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "消息路由参数非法")
		}
		accepted, routeKey, err := sess.server.runtimeHost.RouteMessage(ctx, pluginID, req)
		if err != nil {
			return hostErrorResponse(err)
		}
		return successResponse(map[string]any{"accepted": accepted, "route_key": routeKey})
	case *pb.BridgeToHostFrame_GatewayStateUpdate:
		req, err := decodeGatewayStateUpdate(body.GatewayStateUpdate.GetPayloadJson())
		if err != nil {
			return errorResponse(protocol.ErrorCodeBadPayload, "消息网关状态非法")
		}
		state, routeKey, err := sess.server.runtimeHost.UpdateMessageGatewayStateContext(ctx, pluginID, req)
		if err != nil {
			return hostErrorResponse(err)
		}
		return successResponse(map[string]any{"accepted": true, "ready": state.Ready, "route_key": routeKey})
	case *pb.BridgeToHostFrame_RegisterPlugin:
		reg, err := decodeRegisterPlugin(body.RegisterPlugin.GetRegistrationJson())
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
	case *pb.BridgeToHostFrame_UnregisterPlugin:
		if pluginID == "" {
			return errorResponse(protocol.ErrorCodeBadPayload, "plugin_id 不能为空")
		}
		payload, err := sess.server.runtimeHost.UnregisterPluginDeclaration(pluginID, body.UnregisterPlugin.GetReason())
		if err != nil {
			return hostErrorResponse(err)
		}
		sess.removePlugin(pluginID)
		return successResponse(payload)
	case *pb.BridgeToHostFrame_BootstrapPlugin:
		capabilities := body.BootstrapPlugin.GetCapabilitiesRequired()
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

func (sess *bridgeSession) handleLogBatch(pluginID string, event *pb.LogBatchEvent) {
	entries, err := decodeLogEntries(event.GetEntriesJson())
	if err != nil {
		zap.L().Warn("Bridge 日志批次解析失败", zap.String("plugin_id", pluginID), zap.Error(err))
		return
	}
	sess.server.runtimeHost.HandleRunnerLogs(pluginID, entries)
}

func (sess *bridgeSession) handlePluginStatus(pluginID string, event *pb.PluginStatusEvent) {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return
	}
	sess.server.runtimeHost.MarkPluginRuntimeStatus(pluginID, event.GetStatus(), event.GetReason())
}

func (sess *bridgeSession) requestContext(timeoutMS int64) (context.Context, context.CancelFunc) {
	if timeoutMS <= 0 {
		timeoutMS = bridgeDefaultTimeout
	}
	return context.WithTimeout(sess.stream.Context(), time.Duration(timeoutMS)*time.Millisecond)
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
	ch := make(chan *pb.BridgeResponse, 1)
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
		return protocol.Envelope{}, ctx.Err()
	case <-timer.C:
		return protocol.Envelope{}, fmt.Errorf("请求 %s 超时 (%dms)", method, timeoutMS)
	case <-sess.done:
		return protocol.Envelope{}, fmt.Errorf("插件 %s 的 Bridge 会话已断开", pluginID)
	}
}

func (sess *bridgeSession) enqueue(frame *pb.HostToBridgeFrame) error {
	select {
	case sess.writeCh <- frame:
		return nil
	case <-sess.done:
		return errors.New("Bridge 会话已断开")
	}
}

func (sess *bridgeSession) resolveResponse(requestID uint64, response *pb.BridgeResponse) {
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

func (sess *bridgeSession) close(code codes.Code, message string, normal bool) {
	sess.closeOnce.Do(func() {
		close(sess.done)
		sess.failPending(code, message)
		sess.server.cleanupSession(sess, normal, message)
		sess.wg.Wait()
	})
}

func (sess *bridgeSession) failPending(code codes.Code, message string) {
	errorCode := protocol.ErrorCodePluginCrashed
	if code == codes.Unavailable || code == codes.Canceled {
		errorCode = protocol.ErrorCodePluginCrashed
	}
	sess.pendingMu.Lock()
	defer sess.pendingMu.Unlock()
	for requestID, ch := range sess.pending {
		response := &pb.BridgeResponse{
			Ok:    false,
			Error: &pb.RpcError{Code: string(errorCode), Message: message},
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
}

func (sess *bridgeSession) removePlugin(pluginID string) {
	sess.pluginsMu.Lock()
	delete(sess.plugins, pluginID)
	sess.pluginsMu.Unlock()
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

func successResponse(payload map[string]any) *pb.HostResponse {
	raw, err := encodeJSON(payload)
	if err != nil {
		return errorResponse(protocol.ErrorCodeUnknown, err.Error())
	}
	return &pb.HostResponse{Ok: true, JsonPayload: raw}
}

func errorResponse(code protocol.ErrorCode, message string) *pb.HostResponse {
	return &pb.HostResponse{
		Ok:    false,
		Error: &pb.RpcError{Code: string(code), Message: message},
	}
}

func hostErrorResponse(err error) *pb.HostResponse {
	if err == nil {
		return &pb.HostResponse{Ok: true, JsonPayload: []byte("{}")}
	}
	var declared *host.DeclaredRPCError
	if errors.As(err, &declared) && declared != nil {
		return &pb.HostResponse{Ok: false, Error: &pb.RpcError{
			Code:        string(declared.Code),
			Message:     declared.Message,
			DetailsJson: marshalDetails(declared.Details),
		}}
	}
	var capability *host.CapabilityError
	if errors.As(err, &capability) && capability != nil {
		return &pb.HostResponse{Ok: false, Error: &pb.RpcError{
			Code:        capability.Code,
			Message:     capability.Message,
			DetailsJson: marshalDetails(capability.Details),
		}}
	}
	var gateway *host.GatewayRPCError
	if errors.As(err, &gateway) && gateway != nil {
		return &pb.HostResponse{Ok: false, Error: &pb.RpcError{Code: gateway.Code, Message: gateway.Message}}
	}
	return errorResponse(protocol.ErrorCodeCapabilityFailed, err.Error())
}

func marshalDetails(details map[string]any) []byte {
	if len(details) == 0 {
		return nil
	}
	raw, err := json.Marshal(details)
	if err != nil {
		return nil
	}
	return raw
}

func envelopeFromResponse(requestID uint64, method, pluginID string, response *pb.BridgeResponse) (protocol.Envelope, error) {
	envelope := protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		RequestID:       int64(requestID),
		MessageType:     protocol.MessageTypeResponse,
		Method:          method,
		PluginID:        pluginID,
		TimestampMS:     time.Now().UnixMilli(),
	}
	if response.GetOk() {
		payload, err := decodeJSONObject(response.GetJsonPayload())
		if err != nil {
			return protocol.Envelope{}, fmt.Errorf("Bridge 响应负载解析失败: %w", err)
		}
		envelope.Payload = payload
		return envelope, nil
	}
	rpcError := response.GetError()
	code := string(protocol.ErrorCodeCapabilityFailed)
	message := "Bridge 请求失败"
	var details map[string]any
	if rpcError != nil {
		if rpcError.GetCode() != "" {
			code = rpcError.GetCode()
		}
		if rpcError.GetMessage() != "" {
			message = rpcError.GetMessage()
		}
		details = decodeError(rpcError.GetDetailsJson())
	}
	if details == nil {
		details = map[string]any{}
	}
	envelope.Error = map[string]any{"code": code, "message": message, "details": details}
	return envelope, nil
}

// frameForMethod 把 Host 下行方法映射为强类型帧。
func frameForMethod(requestID uint64, method, pluginID string, payload map[string]any, timeoutMS int64) (*pb.HostToBridgeFrame, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	frame := &pb.HostToBridgeFrame{
		RequestId:   requestID,
		PluginId:    pluginID,
		TimeoutMs:   timeoutMS,
		TimestampMs: time.Now().UnixMilli(),
	}
	raw, err := encodeJSON(payload)
	if err != nil {
		return nil, err
	}
	lifecycle := func(action string) {
		frame.Body = &pb.HostToBridgeFrame_Lifecycle{Lifecycle: &pb.PluginLifecycleRequest{
			Action:   action,
			ArgsJson: raw,
		}}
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
		frame.Body = &pb.HostToBridgeFrame_ConfigUpdated{ConfigUpdated: &pb.ConfigUpdatedRequest{
			ConfigScope:   textField(payload, "config_scope"),
			ConfigVersion: textField(payload, "config_version"),
			ConfigJson:    mustJSON(mapField(payload, "config_data")),
		}}
	case protocol.MethodPluginConfigWidgets:
		frame.Body = &pb.HostToBridgeFrame_ConfigWidgets{ConfigWidgets: &pb.ConfigWidgetsRequest{
			ActionId: textField(payload, "action_id"),
			ArgsJson: raw,
		}}
	case protocol.MethodWebUIReloadDocuments:
		frame.Body = &pb.HostToBridgeFrame_WebuiReload{WebuiReload: &pb.WebUIReloadRequest{}}
	case protocol.MethodPluginDesktopPetButtons:
		frame.Body = &pb.HostToBridgeFrame_DesktopPetButtons{DesktopPetButtons: &pb.DesktopPetButtonsRequest{
			ButtonId: textField(payload, "button_id"),
		}}
	case protocol.MethodPluginInvokeLLMProvider:
		frame.Body = &pb.HostToBridgeFrame_InvokeLlmProvider{InvokeLlmProvider: &pb.InvokeLLMProviderRequest{
			ClientType:  textField(payload, "client_type"),
			Operation:   textField(payload, "operation"),
			RequestJson: mustJSON(mapField(payload, "request")),
		}}
	default:
		frame.Body = &pb.HostToBridgeFrame_InvokeComponent{InvokeComponent: &pb.InvokeComponentRequest{
			Method:        method,
			ComponentName: textField(payload, "component_name"),
			ArgsJson:      mustJSON(mapField(payload, "args")),
		}}
	}
	return frame, nil
}

func mustJSON(value any) []byte {
	raw, err := encodeJSON(value)
	if err != nil {
		return []byte("{}")
	}
	return raw
}
