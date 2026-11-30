package grpcbridge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	capnames "MaiGo/internal/plugin_runtime/capabilities"
	pb "MaiGo/internal/plugin_runtime/grpcbridge/pb"
	"MaiGo/internal/plugin_runtime/host"
	"MaiGo/internal/plugin_runtime/protocol"
)

const testBridgeToken = "phase2-bridge-token"

// 1x1 透明 PNG，满足 UploadStore 的图片校验。
const tinyPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

func newTestBridge(t *testing.T, withGateway bool) (*host.Host, *Server, string) {
	t.Helper()
	instanceRoot := t.TempDir()
	t.Setenv("MAIBOT_INSTANCE_DIR", instanceRoot)
	runtimeHost := host.NewHost()
	runtimeHost.SetInstanceRoot(instanceRoot)
	runtimeHost.RegisterCapability("test.echo", func(_ context.Context, _, _ string, args map[string]any) (any, error) {
		return args, nil
	})
	if withGateway {
		runtimeHost.SetMessageGatewayPort(&fakeGatewayPort{})
	}
	server, err := New(runtimeHost, Config{
		Mode:         ModeRemote,
		Listen:       "127.0.0.1:0",
		Token:        testBridgeToken,
		InstanceRoot: instanceRoot,
	})
	if err != nil {
		t.Fatalf("构造 Bridge 失败: %v", err)
	}
	address, err := server.Start(context.Background())
	if err != nil {
		t.Fatalf("启动 Bridge 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Stop(context.Background())
		_ = runtimeHost.Stop(context.Background())
	})
	return runtimeHost, server, address
}

// fakeGatewayPort 提供消息网关入站注入的最小实现。
type fakeGatewayPort struct {
	mu       sync.Mutex
	messages []map[string]any
}

func (f *fakeGatewayPort) RegisterPluginGatewayDriver(context.Context, capnames.PluginGatewayDriverSpec) error {
	return nil
}

func (f *fakeGatewayPort) RegisterNativeGatewayDriver(context.Context, capnames.NativeGatewayDriverSpec) error {
	return nil
}

func (f *fakeGatewayPort) UnregisterPluginGatewayDriver(context.Context, string, string) error {
	return nil
}

func (f *fakeGatewayPort) ReceiveExternalMessage(context.Context, map[string]any) error { return nil }

func (f *fakeGatewayPort) SendMessageToExternal(context.Context, map[string]any, bool) (bool, error) {
	return true, nil
}

func (f *fakeGatewayPort) ReceiveGatewayMessage(_ context.Context, request capnames.PluginGatewayInboundRequest, message map[string]any) (bool, map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, message)
	return true, map[string]any{
		"platform":   request.Platform,
		"account_id": request.AccountID,
		"scope":      request.Scope,
	}, nil
}

func (f *fakeGatewayPort) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

// mockClient 模拟 python_bridge：一条双向流上同时承载多插件与反向 cap.call。
type mockClient struct {
	t       *testing.T
	conn    *grpc.ClientConn
	stream  pb.PluginBridgeService_ConnectClient
	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[uint64]chan *pb.HostToBridgeFrame

	nextID atomic.Uint64
	done   chan struct{}
	once   sync.Once

	handlerMu sync.Mutex
	handler   func(*pb.HostToBridgeFrame) *pb.BridgeResponse
}

func dialMockClient(t *testing.T, address, token string) *mockClient {
	t.Helper()
	ctx := metadata.AppendToOutgoingContext(context.Background(), authorizationHeader, "Bearer "+token)
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	client := pb.NewPluginBridgeServiceClient(conn)
	stream, err := client.Connect(ctx)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("建立双向流失败: %v", err)
	}
	mock := &mockClient{
		t:       t,
		conn:    conn,
		stream:  stream,
		pending: make(map[uint64]chan *pb.HostToBridgeFrame),
		done:    make(chan struct{}),
	}
	go mock.readLoop()
	t.Cleanup(func() { _ = conn.Close() })
	return mock
}

func (c *mockClient) readLoop() {
	for {
		frame, err := c.stream.Recv()
		if err != nil {
			c.finish()
			return
		}
		if frame.GetResponse() != nil {
			c.resolve(frame.GetRequestId(), frame)
			continue
		}
		if frame.GetHeartbeat() != nil {
			continue
		}
		go func(frame *pb.HostToBridgeFrame) {
			response := c.responseFor(frame)
			if response == nil {
				response = &pb.BridgeResponse{Ok: true, JsonPayload: []byte("{}")}
			}
			_ = c.send(&pb.BridgeToHostFrame{
				RequestId: frame.GetRequestId(),
				Body:      &pb.BridgeToHostFrame_Response{Response: response},
			})
		}(frame)
	}
}

func (c *mockClient) responseFor(frame *pb.HostToBridgeFrame) *pb.BridgeResponse {
	c.handlerMu.Lock()
	handler := c.handler
	c.handlerMu.Unlock()
	if handler == nil {
		return nil
	}
	return handler(frame)
}

func (c *mockClient) setHandler(handler func(*pb.HostToBridgeFrame) *pb.BridgeResponse) {
	c.handlerMu.Lock()
	c.handler = handler
	c.handlerMu.Unlock()
}

func (c *mockClient) send(frame *pb.BridgeToHostFrame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.stream.Send(frame)
}

func (c *mockClient) finish() {
	c.once.Do(func() { close(c.done) })
}

func (c *mockClient) await(requestID uint64) chan *pb.HostToBridgeFrame {
	ch := make(chan *pb.HostToBridgeFrame, 1)
	c.pendingMu.Lock()
	c.pending[requestID] = ch
	c.pendingMu.Unlock()
	return ch
}

func (c *mockClient) resolve(requestID uint64, frame *pb.HostToBridgeFrame) {
	c.pendingMu.Lock()
	ch := c.pending[requestID]
	delete(c.pending, requestID)
	c.pendingMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- frame:
	default:
	}
}

func (c *mockClient) request(ctx context.Context, build func(uint64) *pb.BridgeToHostFrame) (*pb.HostResponse, error) {
	requestID := c.nextID.Add(1)
	ch := c.await(requestID)
	if err := c.send(build(requestID)); err != nil {
		return nil, err
	}
	select {
	case frame := <-ch:
		return frame.GetResponse(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, fmt.Errorf("Bridge 流已关闭")
	case <-time.After(10 * time.Second):
		return nil, fmt.Errorf("等待 Bridge 响应超时")
	}
}

func (c *mockClient) hello(ctx context.Context, bridgeID, mode string, fileProxy bool) error {
	response, err := c.request(ctx, func(id uint64) *pb.BridgeToHostFrame {
		return &pb.BridgeToHostFrame{
			RequestId: id,
			Body: &pb.BridgeToHostFrame_Hello{Hello: &pb.BridgeHelloRequest{
				BridgeId:          bridgeID,
				SdkVersion:        "2.23.0",
				Mode:              mode,
				SessionToken:      testBridgeToken,
				SupportsFileProxy: fileProxy,
			}},
		}
	})
	if err != nil {
		return err
	}
	if response == nil || !response.GetOk() {
		return fmt.Errorf("hello 未被接受: %v", response.GetError().GetMessage())
	}
	return nil
}

func (c *mockClient) register(ctx context.Context, pluginID string, capabilities []string, components []any) (map[string]any, error) {
	reg := map[string]any{
		"plugin_id":             pluginID,
		"display_name":          pluginID,
		"plugin_version":        "1.0.0",
		"plugin_type":           "extension",
		"capabilities_required": capabilities,
		"components":            components,
	}
	raw, _ := json.Marshal(reg)
	response, err := c.request(ctx, func(id uint64) *pb.BridgeToHostFrame {
		return &pb.BridgeToHostFrame{
			RequestId: id,
			PluginId:  pluginID,
			Body:      &pb.BridgeToHostFrame_RegisterPlugin{RegisterPlugin: &pb.RegisterPluginRequest{RegistrationJson: raw}},
		}
	})
	if err != nil {
		return nil, err
	}
	if !response.GetOk() {
		return nil, fmt.Errorf("注册被拒绝: %s", response.GetError().GetMessage())
	}
	return decodeJSONObject(response.GetJsonPayload())
}

func (c *mockClient) unregister(ctx context.Context, pluginID, reason string) error {
	response, err := c.request(ctx, func(id uint64) *pb.BridgeToHostFrame {
		return &pb.BridgeToHostFrame{
			RequestId: id,
			PluginId:  pluginID,
			Body:      &pb.BridgeToHostFrame_UnregisterPlugin{UnregisterPlugin: &pb.UnregisterPluginRequest{Reason: reason}},
		}
	})
	if err != nil {
		return err
	}
	if !response.GetOk() {
		return fmt.Errorf("注销被拒绝: %s", response.GetError().GetMessage())
	}
	return nil
}

func (c *mockClient) capCallRaw(ctx context.Context, pluginID, capability string, args map[string]any) (*pb.HostResponse, error) {
	raw, _ := json.Marshal(args)
	return c.request(ctx, func(id uint64) *pb.BridgeToHostFrame {
		return &pb.BridgeToHostFrame{
			RequestId: id,
			PluginId:  pluginID,
			Body:      &pb.BridgeToHostFrame_CapCall{CapCall: &pb.CapCallRequest{Capability: capability, ArgsJson: raw}},
		}
	})
}

func (c *mockClient) gatewayState(ctx context.Context, pluginID string, payload map[string]any) (*pb.HostResponse, error) {
	raw, _ := json.Marshal(payload)
	return c.request(ctx, func(id uint64) *pb.BridgeToHostFrame {
		return &pb.BridgeToHostFrame{
			RequestId: id,
			PluginId:  pluginID,
			Body:      &pb.BridgeToHostFrame_GatewayStateUpdate{GatewayStateUpdate: &pb.GatewayStateUpdateRequest{PayloadJson: raw}},
		}
	})
}

func (c *mockClient) routeMessage(ctx context.Context, pluginID string, payload map[string]any) (*pb.HostResponse, error) {
	raw, _ := json.Marshal(payload)
	return c.request(ctx, func(id uint64) *pb.BridgeToHostFrame {
		return &pb.BridgeToHostFrame{
			RequestId: id,
			PluginId:  pluginID,
			Body:      &pb.BridgeToHostFrame_RouteMessage{RouteMessage: &pb.RouteMessageRequest{PayloadJson: raw}},
		}
	})
}

func TestBridgeTokenRejected(t *testing.T) {
	_, _, address := newTestBridge(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	client := pb.NewPluginBridgeServiceClient(conn)
	stream, err := client.Connect(ctx)
	if err == nil {
		_ = stream.Send(&pb.BridgeToHostFrame{Body: &pb.BridgeToHostFrame_Hello{Hello: &pb.BridgeHelloRequest{SessionToken: testBridgeToken}}})
		_, err = stream.Recv()
	}
	if err == nil {
		t.Fatal("缺少 Bearer 令牌的连接必须被拒绝")
	}
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("期望 Unauthenticated，实际 %v", err)
	}
}

func TestBridgeHelloSessionTokenRejected(t *testing.T) {
	_, _, address := newTestBridge(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("拨号失败: %v", err)
	}
	defer conn.Close()
	stream, err := pb.NewPluginBridgeServiceClient(conn).Connect(
		metadata.AppendToOutgoingContext(ctx, authorizationHeader, "Bearer "+testBridgeToken))
	if err != nil {
		t.Fatalf("建立双向流失败: %v", err)
	}
	_ = stream.Send(&pb.BridgeToHostFrame{RequestId: 1, Body: &pb.BridgeToHostFrame_Hello{Hello: &pb.BridgeHelloRequest{SessionToken: "wrong"}}})
	if _, err := stream.Recv(); err == nil {
		t.Fatal("首帧会话令牌错误必须被拒绝")
	}
}

func TestBridgeMultiPluginAndBigInteger(t *testing.T) {
	runtimeHost, server, address := newTestBridge(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := dialMockClient(t, address, testBridgeToken)
	if err := client.hello(ctx, "bridge-multi", string(ModeRemote), false); err != nil {
		t.Fatalf("握手失败: %v", err)
	}
	const bigID int64 = 922337203685477580
	for _, pluginID := range []string{"example.bridge.one", "example.bridge.two"} {
		if _, err := client.register(ctx, pluginID, []string{"test.echo"}, nil); err != nil {
			t.Fatalf("注册 %s 失败: %v", pluginID, err)
		}
		if !server.Handles(pluginID) {
			t.Fatalf("插件 %s 未归属该 Bridge 会话", pluginID)
		}
	}
	if len(runtimeHost.ListPlugins()) != 2 {
		t.Fatalf("期望 2 个插件，实际 %d", len(runtimeHost.ListPlugins()))
	}

	response, err := client.capCallRaw(ctx, "example.bridge.one", "test.echo", map[string]any{
		"qq":     int64(bigID),
		"float":  1.5,
		"nested": map[string]any{"user_id": int64(bigID)},
	})
	if err != nil {
		t.Fatalf("能力调用失败: %v", err)
	}
	if !response.GetOk() {
		t.Fatalf("能力调用返回错误: %s", response.GetError().GetMessage())
	}
	if !strings.Contains(string(response.GetJsonPayload()), fmt.Sprintf("%d", int64(bigID))) {
		t.Fatalf("64 位整数在往返中被截断: %s", response.GetJsonPayload())
	}

	// 同一连接上向两个插件下发请求，验证多路复用。
	for _, pluginID := range []string{"example.bridge.one", "example.bridge.two"} {
		envelope, err := server.SendRequest(ctx, protocol.MethodPluginInvokeTool, pluginID, map[string]any{
			"component_name": "noop",
			"args":           map[string]any{},
		}, 5000)
		if err != nil {
			t.Fatalf("向 %s 下发请求失败: %v", pluginID, err)
		}
		if envelope.Error != nil {
			t.Fatalf("向 %s 下发请求返回错误: %v", pluginID, envelope.Error)
		}
	}
}

func TestBridgeReverseCapCallNoDeadlock(t *testing.T) {
	runtimeHost, server, address := newTestBridge(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := dialMockClient(t, address, testBridgeToken)
	if err := client.hello(ctx, "bridge-reverse", string(ModeRemote), false); err != nil {
		t.Fatalf("握手失败: %v", err)
	}
	const pluginID = "example.bridge.reverse"
	if _, err := client.register(ctx, pluginID, []string{"test.echo"}, nil); err != nil {
		t.Fatalf("注册失败: %v", err)
	}

	// 插件执行工具期间反向调用宿主能力：Host 的接收循环必须继续处理上行请求。
	client.setHandler(func(frame *pb.HostToBridgeFrame) *pb.BridgeResponse {
		if frame.GetInvokeComponent() == nil {
			return &pb.BridgeResponse{Ok: true, JsonPayload: []byte("{}")}
		}
		capResponse, err := client.capCallRaw(ctx, pluginID, "test.echo", map[string]any{"during_tool": true})
		if err != nil {
			return &pb.BridgeResponse{Ok: false, Error: &pb.RpcError{Code: "E_UNKNOWN", Message: err.Error()}}
		}
		return &pb.BridgeResponse{Ok: true, JsonPayload: capResponse.GetJsonPayload()}
	})

	envelope, err := server.SendRequest(ctx, protocol.MethodPluginInvokeTool, pluginID, map[string]any{
		"component_name": "blocking_tool",
		"args":           map[string]any{},
	}, 5000)
	if err != nil {
		t.Fatalf("工具调用期间反向 cap.call 发生死锁或失败: %v", err)
	}
	if envelope.Error != nil {
		t.Fatalf("工具调用返回错误: %v", envelope.Error)
	}
	if len(runtimeHost.ListPlugins()) != 1 {
		t.Fatalf("插件应保持注册")
	}
}

func TestBridgeRouteMessage(t *testing.T) {
	runtimeHost, _, address := newTestBridge(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := dialMockClient(t, address, testBridgeToken)
	if err := client.hello(ctx, "bridge-gateway", string(ModeRemote), false); err != nil {
		t.Fatalf("握手失败: %v", err)
	}
	const pluginID = "example.bridge.gateway"
	components := []any{map[string]any{
		"name":           "test_gateway",
		"component_type": host.ComponentTypeMessageGateway,
		"plugin_id":      pluginID,
		"metadata":       map[string]any{"route_type": "duplex"},
	}}
	if _, err := client.register(ctx, pluginID, []string{"test.echo"}, components); err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	state, err := client.gatewayState(ctx, pluginID, map[string]any{
		"gateway_name": "test_gateway",
		"ready":        true,
		"platform":     "qq",
		"account_id":   "10001",
		"scope":        "default",
	})
	if err != nil || !state.GetOk() {
		t.Fatalf("网关状态更新失败: %v %v", err, state.GetError().GetMessage())
	}
	routed, err := client.routeMessage(ctx, pluginID, map[string]any{
		"gateway_name":        "test_gateway",
		"message":             map[string]any{"message_info": map[string]any{"user_info": map[string]any{"user_id": "922337203685477580"}}},
		"external_message_id": "ext-1",
	})
	if err != nil {
		t.Fatalf("消息路由失败: %v", err)
	}
	if !routed.GetOk() {
		t.Fatalf("消息路由返回错误: %s", routed.GetError().GetMessage())
	}
	payload, _ := decodeJSONObject(routed.GetJsonPayload())
	if accepted, _ := payload["accepted"].(bool); !accepted {
		t.Fatalf("消息未被接受: %v", payload)
	}
	port, _ := runtimeHost.MessageGatewayPort().(*fakeGatewayPort)
	if port == nil || port.count() != 1 {
		t.Fatalf("消息网关未收到入站消息")
	}
}

func TestBridgeClaimUploadBytePassthrough(t *testing.T) {
	instanceRoot := t.TempDir()
	t.Setenv("MAIBOT_INSTANCE_DIR", instanceRoot)
	runtimeHost := host.NewHost()
	runtimeHost.SetInstanceRoot(instanceRoot)

	store, err := host.NewUploadStore(t.TempDir())
	if err != nil {
		t.Fatalf("创建上传暂存失败: %v", err)
	}
	dataDir := t.TempDir()
	if _, err := host.RegisterHostCapabilities(runtimeHost, host.HostCapabilityDeps{
		Uploads: store,
		PluginDataDir: func(string) (string, error) {
			return dataDir, nil
		},
	}); err != nil {
		t.Fatalf("注册宿主能力失败: %v", err)
	}
	raw, _ := base64.StdEncoding.DecodeString(tinyPNGBase64)
	const pluginID = "example.bridge.upload"
	token, err := store.Stage(pluginID, raw)
	if err != nil {
		t.Fatalf("暂存上传失败: %v", err)
	}

	server, err := New(runtimeHost, Config{Mode: ModeRemote, Listen: "127.0.0.1:0", Token: testBridgeToken, InstanceRoot: instanceRoot})
	if err != nil {
		t.Fatalf("构造 Bridge 失败: %v", err)
	}
	address, err := server.Start(context.Background())
	if err != nil {
		t.Fatalf("启动 Bridge 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Stop(context.Background())
		_ = runtimeHost.Stop(context.Background())
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := dialMockClient(t, address, testBridgeToken)
	if err := client.hello(ctx, "bridge-upload", string(ModeRemote), true); err != nil {
		t.Fatalf("握手失败: %v", err)
	}
	if _, err := client.register(ctx, pluginID, []string{"webui.claim_upload"}, nil); err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	response, err := client.capCallRaw(ctx, pluginID, "webui.claim_upload", map[string]any{"upload_id": token})
	if err != nil {
		t.Fatalf("claim_upload 调用失败: %v", err)
	}
	if !response.GetOk() {
		t.Fatalf("claim_upload 返回错误: %s", response.GetError().GetMessage())
	}
	payload, err := decodeJSONObject(response.GetJsonPayload())
	if err != nil {
		t.Fatalf("解析 claim_upload 响应失败: %v", err)
	}
	result, _ := payload["result"].(map[string]any)
	upload, _ := result["upload"].(map[string]any)
	if upload == nil {
		t.Fatalf("响应缺少 upload: %v", payload)
	}
	if got, _ := upload["content_base64"].(string); got != tinyPNGBase64 {
		t.Fatalf("远程字节透传内容不一致: %q", got)
	}
	if filename, _ := upload["filename"].(string); !strings.Contains(filename, token) {
		t.Fatalf("远程文件名缺失或错误: %q", filename)
	}
}

func TestBridgeDisconnectCleansAndReconnects(t *testing.T) {
	runtimeHost, server, address := newTestBridge(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	const pluginID = "example.bridge.reconnect"
	first := dialMockClient(t, address, testBridgeToken)
	if err := first.hello(ctx, "bridge-first", string(ModeRemote), false); err != nil {
		t.Fatalf("握手失败: %v", err)
	}
	if _, err := first.register(ctx, pluginID, []string{"test.echo"}, nil); err != nil {
		t.Fatalf("注册失败: %v", err)
	}
	if !server.Handles(pluginID) {
		t.Fatal("插件未归属 Bridge")
	}
	_ = first.conn.Close()

	waitFor(t, 5*time.Second, func() bool {
		return len(runtimeHost.ListPlugins()) == 0 && !server.Handles(pluginID)
	})
	if status := runtimeHost.PluginLoadStatuses()[pluginID]; status != "failed" {
		t.Fatalf("断线后插件状态期望 failed，实际 %q", status)
	}

	second := dialMockClient(t, address, testBridgeToken)
	if err := second.hello(ctx, "bridge-second", string(ModeRemote), false); err != nil {
		t.Fatalf("重连握手失败: %v", err)
	}
	if _, err := second.register(ctx, pluginID, []string{"test.echo"}, nil); err != nil {
		t.Fatalf("重连注册失败: %v", err)
	}
	if !server.Handles(pluginID) {
		t.Fatal("重连后插件未恢复")
	}
	if status := runtimeHost.PluginLoadStatuses()[pluginID]; status != "success" {
		t.Fatalf("重连后插件状态期望 success，实际 %q", status)
	}
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}
