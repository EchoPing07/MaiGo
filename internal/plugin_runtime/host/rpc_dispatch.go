package host

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/vmihailenco/msgpack/v5"
	"go.uber.org/zap"

	"MaiGo/internal/plugin_runtime/protocol"
)

func decodePayload[T any](payload map[string]any) (T, error) {
	var out T
	if payload == nil {
		payload = map[string]any{}
	}
	b, err := msgpack.Marshal(payload)
	if err != nil {
		return out, err
	}
	err = msgpack.Unmarshal(b, &out)
	return out, err
}

func (s *RPCServer) dispatchRequest(ctx context.Context, env protocol.Envelope) protocol.Envelope {
	method := strings.TrimSpace(env.Method)
	switch method {
	case protocol.MethodCapCall:
		return s.handleCapCall(ctx, env)
	case protocol.MethodHostRouteMessage:
		return s.handleRouteMessage(ctx, env)
	case protocol.MethodHostUpdateMessageGatewayState:
		return s.handleUpdateMessageGatewayState(ctx, env)
	case protocol.MethodHostPing, protocol.MethodPing:
		return env.MakeResponse(map[string]any{"pong": true}, nil)
	case protocol.MethodPluginRegisterComponents, protocol.MethodPluginRegisterPlugin:
		return s.handleRegisterPlugin(ctx, env)
	case protocol.MethodPluginBootstrap:
		return s.handleBootstrapPlugin(env)
	case protocol.MethodPluginUnregister:
		return s.handleUnregisterPlugin(env)
	case protocol.MethodRunnerReady:
		return s.handleRunnerReady(env)
	case protocol.MethodRunnerStartupProgress:
		return s.handleStartupProgress(env)
	default:
		return env.MakeErrorResponse(
			string(protocol.ErrorCodeMethodNotAllowed),
			"未注册的方法: "+env.Method,
			nil,
		)
	}
}

func (s *RPCServer) dispatchBroadcast(ctx context.Context, env protocol.Envelope) error {
	err := s.handleBroadcast(ctx, env)
	if err != nil {
		// 广播没有响应信封，失败必须写入 Host 日志，避免解码失败被静默丢弃
		zap.L().Warn("Runner 广播处理失败",
			zap.String("method", env.Method),
			zap.String("plugin_id", env.PluginID),
			zap.Error(err),
		)
	}
	return err
}

func (s *RPCServer) handleBroadcast(ctx context.Context, env protocol.Envelope) error {
	switch env.Method {
	case protocol.MethodRunnerLogBatch:
		entries, err := decodePayload[protocol.LogBatchPayload](env.Payload)
		if err != nil {
			return fmt.Errorf("runner.log_batch payload 非法: %w", err)
		}
		s.host.HandleRunnerLogs(env.PluginID, entries.Entries)
		return nil
	case protocol.MethodRunnerReady:
		_ = s.handleRunnerReady(env)
		return nil
	case protocol.MethodRunnerStartupProgress:
		_ = s.handleStartupProgress(env)
		return nil
	default:
		return nil
	}
}

// capabilityRPCError 将能力调用错误映射为 RPC 错误，透传 CapabilityError 的 code/message/details
func capabilityRPCError(err error) map[string]any {
	var capErr *CapabilityError
	if errors.As(err, &capErr) && capErr != nil {
		details := capErr.Details
		if details == nil {
			details = map[string]any{}
		}
		return map[string]any{"code": capErr.Code, "message": capErr.Message, "details": details}
	}
	return map[string]any{
		"code":    string(protocol.ErrorCodeCapabilityFailed),
		"message": err.Error(),
		"details": map[string]any{},
	}
}

func (s *RPCServer) handleCapCall(ctx context.Context, env protocol.Envelope) protocol.Envelope {
	req, err := decodePayload[protocol.CapabilityRequestPayload](env.Payload)
	if err != nil {
		return env.MakeErrorResponse(string(protocol.ErrorCodeBadPayload), "能力调用 payload 非法", nil)
	}
	result, err := s.host.ExecuteCapabilityCall(ctx, env.PluginID, req.Capability, req.Args)
	if err != nil {
		var declared *DeclaredRPCError
		if errors.As(err, &declared) {
			return env.MakeErrorResponse(string(declared.Code), declared.Message, declared.Details)
		}
		rpcErr := capabilityRPCError(err)
		details, _ := rpcErr["details"].(map[string]any)
		return env.MakeErrorResponse(stringValue(rpcErr["code"]), stringValue(rpcErr["message"]), details)
	}
	return env.MakeResponse(map[string]any{
		"success": true,
		"result":  result,
	}, nil)
}

// declaredRPCEnvelope 把 Host 公共入口的错误还原成协议信封。
func declaredRPCEnvelope(env protocol.Envelope, err error) protocol.Envelope {
	var declared *DeclaredRPCError
	if errors.As(err, &declared) {
		return env.MakeErrorResponse(string(declared.Code), declared.Message, declared.Details)
	}
	return env.MakeErrorResponse(string(protocol.ErrorCodeBadPayload), err.Error(), nil)
}

func (s *RPCServer) handleRegisterPlugin(ctx context.Context, env protocol.Envelope) protocol.Envelope {
	reg, err := decodePayload[protocol.RegisterPluginPayload](env.Payload)
	if err != nil {
		return env.MakeErrorResponse(string(protocol.ErrorCodeBadPayload), "plugin.register payload 非法", nil)
	}
	payload, err := s.host.RegisterPluginDeclaration(ctx, s.RunnerGroup(), reg)
	if err != nil {
		return declaredRPCEnvelope(env, err)
	}
	return env.MakeResponse(payload, nil)
}

func (s *RPCServer) handleUnregisterPlugin(env protocol.Envelope) protocol.Envelope {
	req, err := decodePayload[protocol.UnregisterPluginPayload](env.Payload)
	if err != nil {
		return env.MakeErrorResponse(string(protocol.ErrorCodeBadPayload), "plugin.unregister payload 非法", nil)
	}
	payload, err := s.host.UnregisterPluginDeclaration(req.PluginID, req.Reason)
	if err != nil {
		return declaredRPCEnvelope(env, err)
	}
	return env.MakeResponse(payload, nil)
}

func (s *RPCServer) handleBootstrapPlugin(env protocol.Envelope) protocol.Envelope {
	payload, err := decodePayload[protocol.BootstrapPluginPayload](env.Payload)
	if err != nil {
		return env.MakeErrorResponse(string(protocol.ErrorCodeBadPayload), "plugin.bootstrap payload 非法", nil)
	}
	pluginID := strings.TrimSpace(payload.PluginID)
	if pluginID == "" {
		return env.MakeErrorResponse(string(protocol.ErrorCodeBadPayload), "plugin_id 不能为空", nil)
	}
	if s.host.ManagesGoPlugin(pluginID) {
		return env.MakeErrorResponse(string(protocol.ErrorCodeMethodNotAllowed), "插件由 Go 宿主管理", nil)
	}
	capabilities := make([]string, 0, len(payload.CapabilitiesRequired))
	for _, capability := range payload.CapabilitiesRequired {
		if trimmed := strings.TrimSpace(capability); trimmed != "" {
			capabilities = append(capabilities, trimmed)
		}
	}
	if len(capabilities) > 0 {
		s.host.Authorization().RegisterPlugin(pluginID, capabilities)
	} else {
		s.host.Authorization().Revoke(pluginID)
	}
	return env.MakeResponse(map[string]any{
		"accepted":  true,
		"plugin_id": pluginID,
	}, nil)
}

func countRuntimeComponents(components []protocol.ComponentDeclaration) int {
	count := 0
	for _, component := range components {
		if !IsAPIComponent(component.ComponentType) {
			count++
		}
	}
	return count
}

func (s *RPCServer) handleRunnerReady(env protocol.Envelope) protocol.Envelope {
	payload, err := decodePayload[protocol.RunnerReadyPayload](env.Payload)
	if err != nil {
		return env.MakeErrorResponse(string(protocol.ErrorCodeBadPayload), "runner.ready payload 非法", nil)
	}
	s.host.ApplyRunnerReadyForGroup(payload, s.RunnerGroup())
	return env.MakeResponse(map[string]any{"accepted": true}, nil)
}

// handleStartupProgress 整轮完成前发布逐插件结果
func (s *RPCServer) handleStartupProgress(env protocol.Envelope) protocol.Envelope {
	payload, err := decodePayload[protocol.RunnerStartupProgressPayload](env.Payload)
	if err != nil {
		return env.MakeErrorResponse(string(protocol.ErrorCodeBadPayload), "runner.startup_progress payload 非法", nil)
	}
	accepted := s.host.ApplyRunnerStartupProgressForGroup(payload, s.RunnerGroup())
	return env.MakeResponse(map[string]any{"accepted": accepted}, nil)
}
