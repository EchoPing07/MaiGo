package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
)

// ContractVersion identifies the MaiBot SDK contract this package follows.
const ContractVersion = "2.23.0"

type Metadata struct {
	WireVersion       int                `json:"wire_version"`
	StreamFrames      bool               `json:"stream_frames,omitempty"`
	ID                string             `json:"plugin_id"`
	Version           string             `json:"plugin_version"`
	Components        []Component        `json:"components"`
	DefaultConfig     map[string]any     `json:"default_config,omitempty"`
	ConfigSchema      map[string]any     `json:"config_schema,omitempty"`
	ConfigScopes      []string           `json:"config_reload_subscriptions,omitempty"`
	WebUI             map[string]any     `json:"webui,omitempty"`
	LLMProviders      []LLMProvider      `json:"llm_providers,omitempty"`
	DesktopPetButtons []DesktopPetButton `json:"desktop_pet_buttons,omitempty"`
}

// DesktopPetButton 桌宠扩展菜单中的按钮声明，对齐 SDK 2.21 的 DesktopPetButton。
type DesktopPetButton struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Icon  string `json:"icon"`
	Order int    `json:"order"`
}

type Component struct {
	Type           string           `json:"component_type"`
	Name           string           `json:"name"`
	ChatScope      string           `json:"chat_scope,omitempty"`
	Platforms      []string         `json:"platforms,omitempty"`
	AllowedSession []string         `json:"allowed_session,omitempty"`
	Metadata       map[string]any   `json:"metadata,omitempty"`
	Invoke         ComponentHandler `json:"-"`
}

type ComponentHandler func(*Context, map[string]any) (any, error)

type LLMProvider struct {
	ClientType  string                                              `json:"client_type"`
	Name        string                                              `json:"name"`
	Description string                                              `json:"description,omitempty"`
	Version     string                                              `json:"version,omitempty"`
	Metadata    map[string]any                                      `json:"metadata,omitempty"`
	Formats     map[string]any                                      `json:"formats,omitempty"`
	Invoke      func(*Context, string, map[string]any) (any, error) `json:"-"`
}

type WebUIDocument struct {
	ID       string `json:"id"`
	Entry    string `json:"entry"`
	Document string `json:"document"`
}

type Plugin struct {
	Metadata
	OnLoad         func(*Context) error
	OnUnload       func(*Context) error
	OnConfigUpdate func(*Context, string, map[string]any, string) error
	ValidateConfig func(map[string]any) (map[string]any, error)
	ConfigWidgets  func(*Context, string) (map[string]any, error)
	WebUIDocuments func(*Context) ([]WebUIDocument, error)
	// DesktopPetButtonStates 返回当前按钮状态；点击后 Host 会再次调用它读回最新状态。
	DesktopPetButtonStates func(*Context) (map[string]any, error)
	// OnDesktopPetButtonClick 接收按钮点击，buttonID 为被点击的按钮。
	OnDesktopPetButtonClick func(*Context, string) error
}

type Context struct {
	context.Context
	PluginID   string
	DataDir    string
	RuntimeDir string
	SourceDir  string
	Config     map[string]any
	callHost   func(context.Context, string, map[string]any) (map[string]any, error)
}

func (c *Context) Call(capability string, args map[string]any) (any, error) {
	result, err := c.callHost(c, "cap.call", map[string]any{"capability": capability, "args": args})
	if err != nil {
		return nil, err
	}
	return result["result"], nil
}

// RouteMessageOptions 入站消息路由的附带字段，对齐上游 RouteMessagePayload。
type RouteMessageOptions struct {
	GatewayName       string         `json:"gateway_name,omitempty"`
	RouteMetadata     map[string]any `json:"route_metadata,omitempty"`
	ExternalMessageID string         `json:"external_message_id,omitempty"`
	DedupeKey         string         `json:"dedupe_key,omitempty"`
}

// RouteMessage 把消息网关的入站消息交给宿主主链；accepted 为 false 表示被拒绝或重复。
func (c *Context) RouteMessage(message map[string]any, opts RouteMessageOptions) (bool, map[string]any, error) {
	result, err := c.callHost(c, "host.route_message", map[string]any{
		"gateway_name":        opts.GatewayName,
		"message":             message,
		"route_metadata":      opts.RouteMetadata,
		"external_message_id": opts.ExternalMessageID,
		"dedupe_key":          opts.DedupeKey,
	})
	if err != nil {
		return false, nil, err
	}
	accepted, _ := result["accepted"].(bool)
	routeKey, _ := result["route_key"].(map[string]any)
	return accepted, routeKey, nil
}

// UpdateMessageGatewayState 上报消息网关运行时连接状态，返回宿主记录的连接信息。
func (c *Context) UpdateMessageGatewayState(payload map[string]any) (map[string]any, error) {
	return c.callHost(c, "host.update_message_gateway_state", payload)
}

// Serve exposes one plugin to its host over the process's standard input and output.
func Serve(plugin Plugin) error {
	if plugin.ID == "" || plugin.Version == "" {
		return fmt.Errorf("插件必须声明 ID 与版本")
	}
	plugin.WireVersion = WireVersion
	plugin.StreamFrames = os.Getenv(StreamFramesEnv) == "1"
	w := worker{plugin: plugin, components: make(map[string]Component)}
	for _, component := range plugin.Components {
		key := component.Type + ":" + component.Name
		if component.Name == "" || component.Invoke == nil || w.components[key].Invoke != nil {
			return fmt.Errorf("非法或重复的插件组件 %s", key)
		}
		w.components[key] = component
	}
	for _, provider := range plugin.LLMProviders {
		if provider.ClientType == "" || provider.Invoke == nil {
			return fmt.Errorf("无效的 LLM Provider %s", provider.ClientType)
		}
	}
	ready := make(chan struct{})
	peer := NewPeer(os.Stdin, os.Stdout, func(ctx context.Context, method string, payload map[string]any) (map[string]any, error) {
		<-ready
		return w.dispatch(ctx, method, payload)
	})
	w.peer = peer
	if plugin.StreamFrames {
		peer.EnableStreamFrames()
	}
	close(ready)
	<-peer.Done()
	return nil
}

type worker struct {
	peer       *Peer
	plugin     Plugin
	components map[string]Component
	mu         sync.RWMutex
	active     bool
	running    int
	idle       chan struct{}
	dataDir    string
	runtimeDir string
	sourceDir  string
	config     map[string]any
}

func (w *worker) dispatch(ctx context.Context, method string, args map[string]any) (map[string]any, error) {
	switch method {
	case "plugin.describe":
		data, err := json.Marshal(w.plugin.Metadata)
		if err != nil {
			return nil, err
		}
		var result map[string]any
		err = decodeJSON(data, &result)
		return result, err
	case "plugin.activate":
		return w.activate(ctx, args)
	case "plugin.deactivate":
		return w.deactivate(ctx)
	case "plugin.validate_config":
		config, _ := args["config_data"].(map[string]any)
		if validate := w.plugin.ValidateConfig; validate != nil {
			var err error
			config, err = validate(config)
			if err != nil {
				return nil, err
			}
		}
		return map[string]any{"success": true, "normalized_config": config}, nil
	case "plugin.config_updated":
		return w.updateConfig(ctx, args)
	case "plugin.config_widgets":
		action, _ := args["action_id"].(string)
		if w.plugin.ConfigWidgets == nil {
			if action != "" {
				return nil, fmt.Errorf("未知配置页操作 %s", action)
			}
			return map[string]any{"widgets": []any{}, "values": map[string]any{}}, nil
		}
		widgetContext := w.context(ctx)
		if config, ok := args["config_data"].(map[string]any); ok {
			widgetContext.Config = config
			widgetContext.SourceDir, _ = args["source_dir"].(string)
		}
		return w.plugin.ConfigWidgets(widgetContext, action)
	case "plugin.webui.reload_documents":
		documents := []WebUIDocument{}
		if reload := w.plugin.WebUIDocuments; reload != nil {
			var err error
			documents, err = reload(w.context(ctx))
			if err != nil {
				return nil, err
			}
		}
		return map[string]any{"documents": documents}, nil
	case "plugin.invoke_llm_provider":
		return w.invokeProvider(ctx, args)
	case "plugin.desktop_pet_buttons":
		return w.desktopPetButtons(ctx, args)
	default:
		return w.invoke(ctx, method, args)
	}
}

func (w *worker) context(ctx context.Context) *Context {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return &Context{Context: ctx, PluginID: w.plugin.ID, DataDir: w.dataDir, RuntimeDir: w.runtimeDir, SourceDir: w.sourceDir, Config: cloneConfig(w.config), callHost: w.peer.Call}
}

func cloneConfig(config map[string]any) map[string]any {
	next := maps.Clone(config)
	for key, value := range next {
		next[key] = cloneConfigValue(value)
	}
	return next
}

func cloneConfigValue(value any) any {
	switch item := value.(type) {
	case map[string]any:
		return cloneConfig(item)
	case []any:
		next := make([]any, len(item))
		for index, child := range item {
			next[index] = cloneConfigValue(child)
		}
		return next
	}
	return value
}

func (w *worker) activate(ctx context.Context, args map[string]any) (map[string]any, error) {
	w.mu.Lock()
	w.dataDir, _ = args["data_dir"].(string)
	w.runtimeDir, _ = args["runtime_dir"].(string)
	w.sourceDir, _ = args["source_dir"].(string)
	w.config, _ = args["config_data"].(map[string]any)
	w.mu.Unlock()
	if load := w.plugin.OnLoad; load != nil {
		if err := load(w.context(ctx)); err != nil {
			return nil, err
		}
	}
	w.mu.Lock()
	w.active = true
	w.mu.Unlock()
	return map[string]any{"success": true}, nil
}

func (w *worker) deactivate(ctx context.Context) (map[string]any, error) {
	w.mu.Lock()
	active := w.active
	w.active = false
	idle := w.idle
	w.mu.Unlock()
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
			w.mu.Lock()
			w.active = active
			w.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	if active && w.plugin.OnUnload != nil {
		if err := w.plugin.OnUnload(w.context(ctx)); err != nil {
			w.mu.Lock()
			w.active = true
			w.mu.Unlock()
			return nil, err
		}
	}
	return map[string]any{"success": true}, nil
}

func (w *worker) beginInvocation() (func(), error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.active {
		return nil, fmt.Errorf("插件 %s 未启用", w.plugin.ID)
	}
	if w.running == 0 {
		w.idle = make(chan struct{})
	}
	w.running++
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.running--
		if w.running == 0 {
			close(w.idle)
			w.idle = nil
		}
	}, nil
}

func (w *worker) updateConfig(ctx context.Context, args map[string]any) (map[string]any, error) {
	scope, _ := args["config_scope"].(string)
	version, _ := args["config_version"].(string)
	config, _ := args["config_data"].(map[string]any)
	if handler := w.plugin.OnConfigUpdate; handler != nil {
		if err := handler(w.context(ctx), scope, config, version); err != nil {
			return nil, err
		}
	}
	if scope == "self" {
		w.mu.Lock()
		w.config = config
		w.mu.Unlock()
	}
	return map[string]any{"acknowledged": true}, nil
}

var componentMethods = map[string]string{
	"plugin.invoke_command": "COMMAND", "plugin.invoke_tool": "TOOL", "plugin.invoke_action": "ACTION",
	"plugin.invoke_api": "API", "plugin.invoke_hook": "HOOK_HANDLER", "plugin.emit_event": "EVENT_HANDLER",
	"plugin.invoke_message_gateway": "MESSAGE_GATEWAY", "plugin.invoke_reply_extension": "REPLY_EXTENSION",
}

func (w *worker) invoke(ctx context.Context, method string, payload map[string]any) (map[string]any, error) {
	done, err := w.beginInvocation()
	if err != nil {
		return nil, err
	}
	defer done()
	name, _ := payload["component_name"].(string)
	name = strings.TrimPrefix(name, w.plugin.ID+".")
	kind := componentMethods[method]
	component, ok := w.components[kind+":"+name]
	if !ok {
		return nil, fmt.Errorf("插件组件不存在: %s", name)
	}
	args, _ := payload["args"].(map[string]any)
	result, err := component.Invoke(w.context(ctx), args)
	if err != nil {
		return nil, err
	}
	if kind == "HOOK_HANDLER" {
		if response, ok := result.(map[string]any); ok {
			return response, nil
		}
		return map[string]any{"success": true, "action": "continue", "custom_result": result}, nil
	}
	if kind == "EVENT_HANDLER" {
		if response, ok := result.(map[string]any); ok {
			return response, nil
		}
		return map[string]any{"success": true, "continue_processing": true, "custom_result": result}, nil
	}
	return map[string]any{"success": true, "result": result}, nil
}

func (w *worker) desktopPetButtons(ctx context.Context, args map[string]any) (map[string]any, error) {
	buttonID, _ := args["button_id"].(string)
	c := w.context(ctx)
	if buttonID != "" {
		if w.plugin.OnDesktopPetButtonClick == nil {
			return nil, fmt.Errorf("插件未实现桌宠按钮点击 %s", buttonID)
		}
		if err := w.plugin.OnDesktopPetButtonClick(c, buttonID); err != nil {
			return nil, err
		}
	}
	if w.plugin.DesktopPetButtonStates == nil {
		if len(w.plugin.DesktopPetButtons) == 0 {
			return map[string]any{"buttons": []DesktopPetButton{}, "states": map[string]any{}}, nil
		}
		return nil, fmt.Errorf("插件声明了桌宠按钮但未实现状态回调")
	}
	states, err := w.plugin.DesktopPetButtonStates(c)
	if err != nil {
		return nil, err
	}
	if states == nil {
		states = map[string]any{}
	}
	return map[string]any{"buttons": w.plugin.DesktopPetButtons, "states": states}, nil
}

func (w *worker) invokeProvider(ctx context.Context, payload map[string]any) (map[string]any, error) {
	done, err := w.beginInvocation()
	if err != nil {
		return nil, err
	}
	defer done()
	clientType, _ := payload["client_type"].(string)
	operation, _ := payload["operation"].(string)
	args, _ := payload["request"].(map[string]any)
	for _, provider := range w.plugin.LLMProviders {
		if provider.ClientType != clientType {
			continue
		}
		result, err := provider.Invoke(w.context(ctx), operation, args)
		if err != nil {
			return nil, err
		}
		return map[string]any{"success": true, "result": result}, nil
	}
	return nil, fmt.Errorf("LLM Provider 不存在: %s", clientType)
}
