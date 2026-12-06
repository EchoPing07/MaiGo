package grpcbridge

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/bytedance/sonic"
)

const maxPooledFrameBytes = 256 << 10

var bridgeJSON = sonic.Config{
	CopyString:       true,
	NoEncoderNewline: true,
}.Froze()

var bridgeReadBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 4096)
		return &buf
	},
}

var bridgeWriteBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

func getFrameReadBuffer(size int) (*[]byte, []byte) {
	if size > maxPooledFrameBytes {
		return nil, make([]byte, size)
	}
	bp := bridgeReadBufPool.Get().(*[]byte)
	buf := *bp
	if cap(buf) < size {
		buf = make([]byte, size)
	} else {
		buf = buf[:size]
	}
	*bp = buf
	return bp, buf
}

func putFrameReadBuffer(bp *[]byte) {
	if bp == nil || cap(*bp) > maxPooledFrameBytes {
		return
	}
	*bp = (*bp)[:0]
	bridgeReadBufPool.Put(bp)
}

// BridgeToHostFrame Python Bridge 发往主核的帧。
type BridgeToHostFrame struct {
	RequestID          uint64                     `json:"request_id,omitempty"`
	PluginID           string                     `json:"plugin_id,omitempty"`
	TimeoutMS          int64                      `json:"timeout_ms,omitempty"`
	TimestampMS        int64                      `json:"timestamp_ms,omitempty"`
	Kind               string                     `json:"kind"`
	Response           *BridgeResponse            `json:"response,omitempty"`
	Hello              *BridgeHelloRequest        `json:"hello,omitempty"`
	RegisterPlugin     *RegisterPluginRequest     `json:"register_plugin,omitempty"`
	UnregisterPlugin   *UnregisterPluginRequest   `json:"unregister_plugin,omitempty"`
	BootstrapPlugin    *BootstrapPluginRequest    `json:"bootstrap_plugin,omitempty"`
	CapCall            *CapCallRequest            `json:"cap_call,omitempty"`
	RouteMessage       *RouteMessageRequest       `json:"route_message,omitempty"`
	GatewayStateUpdate *GatewayStateUpdateRequest `json:"gateway_state_update,omitempty"`
	Heartbeat          *HeartbeatPayload          `json:"heartbeat,omitempty"`
	LogBatch           *LogBatchEvent             `json:"log_batch,omitempty"`
	PluginStatus       *PluginStatusEvent         `json:"plugin_status,omitempty"`
}

// HostToBridgeFrame 主核发往 Python Bridge 的帧。
type HostToBridgeFrame struct {
	RequestID         uint64                    `json:"request_id,omitempty"`
	PluginID          string                    `json:"plugin_id,omitempty"`
	TimeoutMS         int64                     `json:"timeout_ms,omitempty"`
	TimestampMS       int64                     `json:"timestamp_ms,omitempty"`
	Kind              string                    `json:"kind"`
	Response          *HostResponse             `json:"response,omitempty"`
	Lifecycle         *PluginLifecycleRequest   `json:"lifecycle,omitempty"`
	ConfigUpdated     *ConfigUpdatedRequest     `json:"config_updated,omitempty"`
	ConfigWidgets     *ConfigWidgetsRequest     `json:"config_widgets,omitempty"`
	WebUIReload       *WebUIReloadRequest       `json:"webui_reload,omitempty"`
	DesktopPetButtons *DesktopPetButtonsRequest `json:"desktop_pet_buttons,omitempty"`
	InvokeComponent   *InvokeComponentRequest   `json:"invoke_component,omitempty"`
	InvokeLLMProvider *InvokeLLMProviderRequest `json:"invoke_llm_provider,omitempty"`
	Heartbeat         *HeartbeatPayload         `json:"heartbeat,omitempty"`
	Cancel            *CancelRequest            `json:"cancel,omitempty"`
}

type RPCError struct {
	Code    string          `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	Details json.RawMessage `json:"details,omitempty"`
}

type BridgeResponse struct {
	OK          bool            `json:"ok"`
	JSONPayload json.RawMessage `json:"json_payload,omitempty"`
	Error       *RPCError       `json:"error,omitempty"`
}

type HostResponse struct {
	OK          bool            `json:"ok"`
	JSONPayload json.RawMessage `json:"json_payload,omitempty"`
	Error       *RPCError       `json:"error,omitempty"`
}

type BridgeHelloRequest struct {
	BridgeID            string   `json:"bridge_id,omitempty"`
	SDKVersion          string   `json:"sdk_version,omitempty"`
	Mode                string   `json:"mode,omitempty"`
	SessionToken        string   `json:"session_token,omitempty"`
	SupportsFileProxy   bool     `json:"supports_file_proxy,omitempty"`
	DiscoveredPluginIDs []string `json:"discovered_plugin_ids,omitempty"`
}

type RegisterPluginRequest struct {
	Registration json.RawMessage `json:"registration,omitempty"`
}

type UnregisterPluginRequest struct {
	Reason string `json:"reason,omitempty"`
}

type BootstrapPluginRequest struct {
	PluginVersion        string   `json:"plugin_version,omitempty"`
	PluginType           string   `json:"plugin_type,omitempty"`
	CapabilitiesRequired []string `json:"capabilities_required,omitempty"`
}

type CapCallRequest struct {
	Capability string          `json:"capability,omitempty"`
	Args       json.RawMessage `json:"args,omitempty"`
}

type RouteMessageRequest struct {
	Payload json.RawMessage `json:"payload,omitempty"`
}

type GatewayStateUpdateRequest struct {
	Payload json.RawMessage `json:"payload,omitempty"`
}

type LogBatchEvent struct {
	Entries json.RawMessage `json:"entries,omitempty"`
}

type PluginStatusEvent struct {
	Status string `json:"status,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type PluginLifecycleRequest struct {
	Action string          `json:"action,omitempty"`
	Args   json.RawMessage `json:"args,omitempty"`
}

type ConfigUpdatedRequest struct {
	ConfigScope   string          `json:"config_scope,omitempty"`
	ConfigVersion string          `json:"config_version,omitempty"`
	Config        json.RawMessage `json:"config,omitempty"`
}

type ConfigWidgetsRequest struct {
	ActionID string          `json:"action_id,omitempty"`
	Args     json.RawMessage `json:"args,omitempty"`
}

type WebUIReloadRequest struct{}

type DesktopPetButtonsRequest struct {
	ButtonID string `json:"button_id,omitempty"`
}

type InvokeComponentRequest struct {
	Method        string          `json:"method,omitempty"`
	ComponentName string          `json:"component_name,omitempty"`
	Args          json.RawMessage `json:"args,omitempty"`
}

type InvokeLLMProviderRequest struct {
	ClientType string          `json:"client_type,omitempty"`
	Operation  string          `json:"operation,omitempty"`
	Request    json.RawMessage `json:"request,omitempty"`
}

type HeartbeatPayload struct {
	UptimeMS      int64    `json:"uptime_ms,omitempty"`
	LoadedPlugins []string `json:"loaded_plugins,omitempty"`
}

type CancelRequest struct {
	TargetRequestID uint64 `json:"target_request_id,omitempty"`
}

func readBridgeFrame(r io.Reader, dst *BridgeToHostFrame) error {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || int(size) > maxBridgeFrameBytes {
		return fmt.Errorf("Bridge 帧长度非法: %d", size)
	}
	bp, buf := getFrameReadBuffer(int(size))
	defer putFrameReadBuffer(bp)
	if _, err := io.ReadFull(r, buf); err != nil {
		return err
	}
	if err := bridgeJSON.Unmarshal(buf, dst); err != nil {
		return fmt.Errorf("解析 Bridge 帧失败: %w", err)
	}
	return nil
}

func writeBridgeFrame(w io.Writer, frame *HostToBridgeFrame) error {
	buf := bridgeWriteBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledFrameBytes {
			buf.Reset()
			bridgeWriteBufPool.Put(buf)
		}
	}()
	buf.Write([]byte{0, 0, 0, 0})
	if err := bridgeJSON.NewEncoder(buf).Encode(frame); err != nil {
		return err
	}
	raw := buf.Bytes()
	payloadLen := len(raw) - 4
	if payloadLen <= 0 || payloadLen > maxBridgeFrameBytes {
		return errors.New("Bridge 输出帧超出长度限制")
	}
	binary.BigEndian.PutUint32(raw[:4], uint32(payloadLen))
	_, err := w.Write(raw)
	return err
}
