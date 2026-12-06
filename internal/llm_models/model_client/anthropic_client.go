package model_client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"MaiGo/internal/llm_models/contract"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/eino/schema/claude"
)

type anthropicClient struct {
	cfg    ModelConfig
	client *http.Client
}

func newAnthropicClient(cfg ModelConfig) (*anthropicClient, error) {
	if _, err := AnthropicEndpoint(cfg.BaseURL, "/messages"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, fmt.Errorf("Anthropic model 不能为空")
	}
	client := newLLMHTTPClientForKey(llmHTTPClientIsolationKey(cfg.ProviderName, cfg.ClientType, cfg.BaseURL), cfg.Timeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &anthropicClient{cfg: cfg, client: client}, nil
}

func AnthropicEndpoint(baseURL, endpoint string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("Anthropic base_url 无效")
	}
	path := strings.TrimRight(u.Path, "/")
	if endpoint == "/models" && u.Scheme == "https" && u.Host == "api.deepseek.com" &&
		(path == "/anthropic" || path == "/anthropic/v1") {
		path = ""
	} else if !strings.HasSuffix(path, "/v1") {
		path += "/v1"
	}
	u.Path = path + "/" + strings.TrimLeft(endpoint, "/")
	u.RawPath = ""
	return u, nil
}

func ApplyAnthropicHTTPOptions(req *http.Request, cfg ModelConfig) {
	auth := buildOpenAICompatAuth(cfg)
	req.Header.Set("anthropic-version", "2023-06-01")
	for key, value := range auth.Headers {
		req.Header.Set(key, value)
	}
	if auth.APIKey != "" {
		req.Header.Set("x-api-key", auth.APIKey)
	}
	query := req.URL.Query()
	for key, value := range auth.Query {
		query.Set(key, value)
	}
	req.URL.RawQuery = query.Encode()
}

func (c *anthropicClient) Generate(ctx context.Context, input []*schema.AgenticMessage, opts ...model.Option) (*schema.AgenticMessage, error) {
	return c.generate(ctx, input, c.cfg.ForceStreamMode, opts...)
}

func (c *anthropicClient) Stream(ctx context.Context, input []*schema.AgenticMessage, opts ...model.Option) (*schema.StreamReader[*schema.AgenticMessage], error) {
	message, err := c.generate(ctx, input, true, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.AgenticMessage{message}), nil
}

func (c *anthropicClient) generate(ctx context.Context, input []*schema.AgenticMessage, stream bool, opts ...model.Option) (*schema.AgenticMessage, error) {
	started := time.Now()
	recorder := snapshotAttemptRecorderFromContext(ctx)
	options := model.GetCommonOptions(&model.Options{}, opts...)
	resolveEffectiveParams(c.cfg, options)
	cfg := c.cfg
	if options.Model != nil && strings.TrimSpace(*options.Model) != "" {
		cfg.Model = strings.TrimSpace(*options.Model)
	}
	format := effectiveResponseFormat(ctx, cfg.ResponseFormat)
	items, err := contextItemsForConfig(input, cfg)
	var payload map[string]any
	var message *schema.AgenticMessage
	scope := ContextProviderScope{
		SchemaVersion: ProviderReplaySchemaVersion, ClientType: "anthropic",
		ProviderName: cfg.ProviderName, ModelIdentifier: cfg.Model,
		EndpointFingerprint: buildProviderEndpointFingerprint("anthropic", cfg.BaseURL),
	}
	if scope.ProviderName == "" {
		scope.ProviderName = "anthropic"
	}
	if err == nil {
		payload, err = buildAnthropicPayload(items, scope, cfg, options, format, stream)
	}
	if err == nil {
		var response anthropicResponse
		response, err = c.execute(ctx, payload, stream)
		if err == nil {
			message, err = response.message(scope)
		}
	}
	if err != nil {
		spec := newRequestSnapshotSpec(ctx, cfg, "anthropic_messages", "response", input, options, payload, map[string]any{"stream": stream})
		spec.StartedAt = started
		spec.LogicalTurnID = snapshotLogicalTurnID(recorder)
		spec.Error = err
		recordSnapshotAttempt(recorder, &spec, started)
		return nil, captureRequestSnapshot(spec)
	}
	recordGenerationCacheUsage(ctx, cfg, items, options, format, message)
	return message, nil
}

func buildAnthropicPayload(items []ContextItem, scope ContextProviderScope, cfg ModelConfig, options *model.Options, format any, stream bool) (map[string]any, error) {
	type turn struct {
		Role    string           `json:"role"`
		Content []map[string]any `json:"content"`
	}
	turns := []turn{}
	system := []map[string]any{}
	for _, item := range items {
		var role string
		var blocks []map[string]any
		switch item.Type {
		case ContextItemSystemMessage, ContextItemUserMessage, ContextItemAssistantMessage:
			role = string(item.Role())
			for _, part := range item.Parts {
				switch {
				case part.Type == ContextPartText:
					blocks = append(blocks, map[string]any{"type": "text", "text": part.Text})
				case part.Type == ContextPartRefusal && role != "system":
					blocks = append(blocks, map[string]any{"type": "text", "text": part.Refusal})
				case part.Type == ContextPartImage && role == "user":
					blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{
						"type": "base64", "media_type": "image/" + part.NormalizedImageFormat(), "data": part.ImageBase64,
					}})
				default:
					return nil, fmt.Errorf("Anthropic 不支持 %s 消息中的 %s 内容", role, part.Type)
				}
			}
			if role == "system" {
				system = append(system, blocks...)
				continue
			}
		case ContextItemFunctionCall:
			if item.ToolCall == nil {
				continue
			}
			role = "assistant"
			blocks = []map[string]any{{"type": "tool_use", "id": item.ToolCall.CallID, "name": item.ToolCall.FuncName, "input": item.ToolCall.Args}}
		case ContextItemFunctionCallOutput:
			role = "user"
			blocks = []map[string]any{{"type": "tool_result", "tool_use_id": item.CallID, "content": item.Output, "is_error": !item.Success}}
		case ContextItemReasoning:
			if item.Replay == nil || item.Replay.Scope != scope {
				continue
			}
			block, err := item.Replay.Materialize()
			if err != nil {
				return nil, err
			}
			role = "assistant"
			blocks = []map[string]any{block}
		}
		if len(blocks) == 0 {
			continue
		}
		if len(turns) == 0 || turns[len(turns)-1].Role != role {
			turns = append(turns, turn{Role: role})
		}
		last := &turns[len(turns)-1]
		if blocks[0]["type"] == "tool_result" {
			index := 0
			for index < len(last.Content) && last.Content[index]["type"] == "tool_result" {
				index++
			}
			last.Content = slices.Insert(last.Content, index, blocks...)
		} else {
			last.Content = append(last.Content, blocks...)
		}
	}
	maxTokens := 4096
	if options.MaxTokens != nil {
		maxTokens = *options.MaxTokens
	}
	payload := map[string]any{"model": scope.ModelIdentifier, "messages": turns, "max_tokens": maxTokens}
	for _, key := range []string{"cache_control", "metadata", "output_config", "service_tier", "stop_sequences", "thinking", "top_k", "top_p"} {
		if value, ok := cfg.ExtraParams[key]; ok {
			payload[key] = value
		}
	}
	thinking, _ := payload["thinking"].(map[string]any)
	_, extraTemperature := cfg.ExtraParams["temperature"]
	if options.Temperature != nil && (cfg.ModelTemperature != nil || extraTemperature) &&
		thinking["type"] != "adaptive" && thinking["type"] != "enabled" {
		payload["temperature"] = *options.Temperature
	}
	toolDefinitions, err := BuildChatToolDefinitions(options.Tools)
	if err != nil {
		return nil, err
	}
	if len(toolDefinitions) > 0 {
		tools := make([]map[string]any, 0, len(toolDefinitions))
		for _, definition := range toolDefinitions {
			tool := definition["function"].(map[string]any)
			tools = append(tools, map[string]any{"name": tool["name"], "description": tool["description"], "input_schema": tool["parameters"]})
		}
		payload["tools"] = tools
		if ChatToolChoiceValue(options) == "none" {
			payload["tool_choice"] = map[string]any{"type": "none"}
		}
	}
	spec, err := contract.ParseResponseFormat(format)
	if err != nil {
		return nil, err
	}
	switch spec.Kind {
	case "json_schema":
		raw, err := json.Marshal(spec.Schema["schema"])
		if err != nil {
			return nil, err
		}
		var closed map[string]any
		if err := json.Unmarshal(raw, &closed); err != nil {
			return nil, err
		}
		closeAnthropicObjectSchemas(closed)
		config, _ := payload["output_config"].(map[string]any)
		config = cloneAnyMap(config)
		if config == nil {
			config = map[string]any{}
		}
		config["format"] = map[string]any{"type": "json_schema", "schema": closed}
		payload["output_config"] = config
	case "json_object":
		system = append(system, map[string]any{"type": "text", "text": "Respond with a valid JSON object only."})
	}
	if len(system) > 0 {
		payload["system"] = system
	}
	if stream {
		payload["stream"] = true
	}
	return payload, nil
}

func closeAnthropicObjectSchemas(schema map[string]any) {
	if schema["type"] == "object" {
		if _, ok := schema["additionalProperties"]; !ok {
			schema["additionalProperties"] = false
		}
	}
	for _, key := range []string{"properties", "$defs", "definitions"} {
		fields, _ := schema[key].(map[string]any)
		for _, field := range fields {
			child, _ := field.(map[string]any)
			closeAnthropicObjectSchemas(child)
		}
	}
	for _, key := range []string{"anyOf", "allOf", "oneOf", "prefixItems"} {
		fields, _ := schema[key].([]any)
		for _, field := range fields {
			child, _ := field.(map[string]any)
			closeAnthropicObjectSchemas(child)
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		closeAnthropicObjectSchemas(items)
	}
}

func (c *anthropicClient) execute(ctx context.Context, payload map[string]any, stream bool) (anthropicResponse, error) {
	var response anthropicResponse
	body, err := json.Marshal(payload)
	if err != nil {
		return response, err
	}
	endpoint, err := AnthropicEndpoint(c.cfg.BaseURL, "/messages")
	if err != nil {
		return response, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return response, err
	}
	req.Header.Set("Content-Type", "application/json")
	ApplyAnthropicHTTPOptions(req, c.cfg)
	resp, err := c.client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		switch {
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			return response, &HTTPStatusError{StatusCode: resp.StatusCode, Message: truncateErrBody(raw), Op: "anthropic", RequestID: providerRequestID(resp.Header)}
		case stream:
			response, err = collectAnthropicStream(resp.Body)
		default:
			err = json.NewDecoder(resp.Body).Decode(&response)
		}
	}
	if err == nil {
		return response, nil
	}
	if abort := abortErrorFromContext(ctx); abort != nil {
		return response, abort
	}
	var status *HTTPStatusError
	var parse *ParseError
	switch {
	case errors.As(err, &status), errors.As(err, &parse):
		return response, err
	case errors.Is(err, context.DeadlineExceeded):
		return response, &HTTPStatusError{StatusCode: http.StatusRequestTimeout, Message: "Anthropic Messages 请求超时", Op: "anthropic"}
	case resp == nil:
		return response, &NetworkError{Err: err}
	default:
		return response, &ParseError{Message: "Anthropic Messages 响应格式错误", Err: err}
	}
}

type anthropicResponse struct {
	ID         string           `json:"id"`
	Content    []map[string]any `json:"content"`
	StopReason string           `json:"stop_reason"`
	Usage      anthropicUsage   `json:"usage"`
}

type anthropicUsage struct {
	Input         *int `json:"input_tokens"`
	Output        *int `json:"output_tokens"`
	CacheRead     *int `json:"cache_read_input_tokens"`
	CacheCreation *int `json:"cache_creation_input_tokens"`
}

func (r anthropicResponse) message(scope ContextProviderScope) (*schema.AgenticMessage, error) {
	message := &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant}
	for _, block := range r.Content {
		switch block["type"] {
		case "text":
			if text, _ := block["text"].(string); text != "" {
				part := schema.NewContentBlock(&schema.AssistantGenText{Text: text})
				if r.StopReason == "refusal" {
					part.Extra = map[string]any{"provider_refusal": true}
				}
				message.ContentBlocks = append(message.ContentBlocks, part)
			}
		case "thinking", "redacted_thinking":
			text, _ := block["thinking"].(string)
			part := schema.NewContentBlock(&schema.Reasoning{Text: text})
			part.Extra = providerReasoningReplayExtra(scope, block)
			message.ContentBlocks = append(message.ContentBlocks, part)
		case "tool_use":
			id, _ := block["id"].(string)
			name, _ := block["name"].(string)
			input, _ := block["input"].(map[string]any)
			if id == "" || name == "" || input == nil {
				return nil, &ParseError{Message: "Anthropic tool_use 缺少 id、name 或 input"}
			}
			args, err := json.Marshal(input)
			if err != nil {
				return nil, err
			}
			message.ContentBlocks = append(message.ContentBlocks, schema.NewContentBlock(&schema.FunctionToolCall{CallID: id, Name: name, Arguments: string(args)}))
		}
	}
	if len(message.ContentBlocks) == 0 {
		return nil, &EmptyResponseError{Message: "Anthropic Messages 响应为空（" + r.StopReason + "）"}
	}
	if r.Usage.Input == nil || r.Usage.Output == nil {
		return nil, &ParseError{Message: "Anthropic Messages 缺少 token 用量"}
	}
	details := &contract.TokenUsageDetails{PromptCacheMissTokens: *r.Usage.Input}
	if r.Usage.CacheRead != nil {
		details.PromptCacheHitTokens = *r.Usage.CacheRead
	}
	if r.Usage.CacheCreation != nil {
		details.PromptCacheMissTokens += *r.Usage.CacheCreation
	}
	details.PromptCacheReported = r.Usage.CacheRead != nil || r.Usage.CacheCreation != nil
	prompt := details.PromptCacheHitTokens + details.PromptCacheMissTokens
	message.ResponseMeta = &schema.AgenticResponseMeta{
		ClaudeExtension: &claude.ResponseMetaExtension{ID: r.ID, StopReason: r.StopReason},
		Extension:       details,
		TokenUsage: &schema.TokenUsage{
			PromptTokens: prompt, CompletionTokens: *r.Usage.Output, TotalTokens: prompt + *r.Usage.Output,
			PromptTokenDetails: schema.PromptTokenDetails{CachedTokens: details.PromptCacheHitTokens},
		},
	}
	return message, nil
}

func collectAnthropicStream(body io.Reader) (anthropicResponse, error) {
	var response anthropicResponse
	blocks := map[int]map[string]any{}
	inputs := map[int]*strings.Builder{}
	reader := bufio.NewReader(body)
	var data []string
	for {
		raw, err := reader.ReadString('\n')
		line := strings.TrimRight(raw, "\r\n")
		if err != nil {
			if err != io.EOF {
				return response, err
			}
			return response, &ParseError{Message: "Anthropic Messages 响应流在 message_stop 前结束"}
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(line[5:], " "))
		}
		if line != "" || len(data) == 0 {
			continue
		}
		var event struct {
			Type    string            `json:"type"`
			Message json.RawMessage   `json:"message"`
			Index   int               `json:"index"`
			Block   map[string]any    `json:"content_block"`
			Delta   map[string]string `json:"delta"`
			Usage   json.RawMessage   `json:"usage"`
			Error   struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(strings.Join(data, "\n")), &event); err != nil {
			return response, err
		}
		data = data[:0]
		switch event.Type {
		case "message_start":
			if err := json.Unmarshal(event.Message, &response); err != nil {
				return response, err
			}
		case "content_block_start":
			blocks[event.Index] = event.Block
		case "content_block_delta":
			block := blocks[event.Index]
			if block == nil {
				return response, &ParseError{Message: "Anthropic Messages 响应流缺少 content_block_start"}
			}
			for _, key := range []string{"text", "thinking", "signature"} {
				if delta, ok := event.Delta[key]; ok {
					value, _ := block[key].(string)
					block[key] = value + delta
				}
			}
			if delta, ok := event.Delta["partial_json"]; ok {
				if inputs[event.Index] == nil {
					inputs[event.Index] = &strings.Builder{}
				}
				inputs[event.Index].WriteString(delta)
			}
		case "content_block_stop":
			if input := inputs[event.Index]; input != nil {
				var args map[string]any
				if err := json.Unmarshal([]byte(input.String()), &args); err != nil {
					return response, err
				}
				blocks[event.Index]["input"] = args
				delete(inputs, event.Index)
			}
		case "message_delta":
			response.StopReason = event.Delta["stop_reason"]
			if len(event.Usage) != 0 {
				var usage anthropicUsage
				if err := json.Unmarshal(event.Usage, &usage); err != nil {
					return response, err
				}
				if usage.Input != nil {
					response.Usage.Input = usage.Input
				}
				if usage.Output != nil {
					response.Usage.Output = usage.Output
				}
				if usage.CacheRead != nil {
					response.Usage.CacheRead = usage.CacheRead
				}
				if usage.CacheCreation != nil {
					response.Usage.CacheCreation = usage.CacheCreation
				}
			}
		case "message_stop":
			if len(inputs) != 0 {
				return response, &ParseError{Message: "Anthropic Messages 工具参数尚未完成"}
			}
			indices := make([]int, 0, len(blocks))
			for index := range blocks {
				indices = append(indices, index)
			}
			slices.Sort(indices)
			response.Content = response.Content[:0]
			for _, index := range indices {
				response.Content = append(response.Content, blocks[index])
			}
			return response, nil
		case "error":
			status := map[string]int{"overloaded_error": 529, "rate_limit_error": 429, "api_error": 500}[event.Error.Type]
			if status == 0 {
				status = http.StatusBadRequest
			}
			return response, &HTTPStatusError{StatusCode: status, Message: event.Error.Message, Op: "anthropic"}
		}
	}
}
