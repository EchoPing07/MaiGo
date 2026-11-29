// Package thinkingprobe 对齐 MaiBot src/webui/services/thinking_probe.py
package thinkingprobe

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"

	maibotcfg "MaiGo/internal/config/maibot"
	networksecurity "MaiGo/internal/common/network_security"
	"MaiGo/internal/llm_models/contract"
	"MaiGo/internal/llm_models/model_client"
)

const (
	probeTimeoutSeconds = 20.0
	probeBatchSize      = 2
	probeMaxTokens      = 1024
	probePrompt         = "A box contains 12 red, 9 blue and 7 green balls. Without looking, what is the minimum number " +
		"of balls you must draw to guarantee at least 4 balls of the same color? Give only the answer."
)

// Mode 思考参数探测格式
type Mode string

const (
	ModeThinkingType          Mode = "thinking_type"
	ModeEnableThinking        Mode = "enable_thinking"
	ModeReasoningEffortNested Mode = "reasoning_effort_nested"
	ModeReasoningEffort       Mode = "reasoning_effort"
)

var probeModes = []Mode{
	ModeThinkingType, ModeEnableThinking, ModeReasoningEffortNested, ModeReasoningEffort,
}

var thinkingKeys = map[string]struct{}{
	"thinking": {}, "enable_thinking": {}, "reasoning_effort": {}, "thinking_budget": {}, "thinking_config": {},
}

var controlledKeys = map[string]struct{}{
	"model": {}, "messages": {}, "input": {}, "prompt": {}, "instructions": {}, "stream": {}, "stream_options": {}, "n": {}, "stop": {},
	"max_tokens": {}, "max_completion_tokens": {}, "max_output_tokens": {}, "tools": {}, "tool_choice": {}, "parallel_tool_calls": {},
	"functions": {}, "function_call": {}, "response_format": {}, "text": {}, "store": {}, "background": {}, "previous_response_id": {},
	"conversation": {}, "temperature": {},
}

// Request 探测草稿模型思考参数
type Request struct {
	APIProvider       string         `json:"api_provider"`
	ModelIdentifier   string         `json:"model_identifier"`
	ExtraParams       map[string]any `json:"extra_params"`
	ForceStreamMode   bool           `json:"force_stream_mode"`
}

// Attempt 单个模式的探测结果
type Attempt struct {
	Mode    Mode   `json:"mode"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// Response 探测汇总
type Response struct {
	Status   string    `json:"status"`
	Matches  []Mode    `json:"matches"`
	Attempts []Attempt `json:"attempts"`
	Message  string    `json:"message"`
}

type probeObservation struct {
	text       string
	reasoning  bool
	complete   bool
	refused    bool
}

// Probe 对照开启/关闭思考参数，识别兼容格式
func Probe(ctx context.Context, provider maibotcfg.APIProvider, req Request, shouldStop func() bool) Response {
	attempts := make([]Attempt, 0)
	matches := make([]Mode, 0)
	var stopMu sync.Mutex
	stopped := false

	stopRequested := func() bool {
		stopMu.Lock()
		defer stopMu.Unlock()
		if stopped {
			return true
		}
		if shouldStop != nil && shouldStop() {
			stopped = true
			return true
		}
		return stopped
	}

	client, baseURL, err := newProbeHTTPClient(provider, req.ExtraParams)
	if err != nil {
		return inconclusiveResponse(attempts, "无法测试此厂商地址或请求参数，请检查配置")
	}

	probeCtx := ctx
	for start := 0; start < len(probeModes); start += probeBatchSize {
		if stopRequested() {
			break
		}
		end := start + probeBatchSize
		if end > len(probeModes) {
			end = len(probeModes)
		}
		batch := probeModes[start:end]
		batchAttempts := make([]*Attempt, len(batch))
		var wg sync.WaitGroup
		for i, mode := range batch {
			wg.Add(1)
			go func(idx int, m Mode) {
				defer wg.Done()
				batchAttempts[idx] = probeMode(probeCtx, client, baseURL, provider, req, m, stopRequested)
			}(i, mode)
		}
		wg.Wait()
		for _, attempt := range batchAttempts {
			if attempt == nil {
				continue
			}
			attempts = append(attempts, *attempt)
			if attempt.Status == "matched" {
				matches = append(matches, attempt.Mode)
			}
			if attempt.Status == "rejected" {
				code := attempt.Message
				if strings.Contains(code, "HTTP 401") || strings.Contains(code, "HTTP 403") ||
					strings.Contains(code, "HTTP 429") || strings.Contains(code, "HTTP 404") {
					stopMu.Lock()
					stopped = true
					stopMu.Unlock()
				}
			}
			if attempt.Status == "inconclusive" && (strings.Contains(attempt.Message, "超时") || strings.Contains(attempt.Message, "连接")) {
				stopMu.Lock()
				stopped = true
				stopMu.Unlock()
			}
		}
	}

	status := "inconclusive"
	message := "未能可靠匹配思考参数模式，请查看各项测试结果"
	if len(matches) > 0 {
		status = "matched"
		message = "已找到通过开关对照测试的参数模式"
	}
	return Response{Status: status, Matches: matches, Attempts: attempts, Message: message}
}

func inconclusiveResponse(attempts []Attempt, message string) Response {
	return Response{
		Status: "inconclusive", Matches: []Mode{}, Attempts: attempts,
		Message: message,
	}
}

func probeMode(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	provider maibotcfg.APIProvider,
	req Request,
	mode Mode,
	stopRequested func() bool,
) *Attempt {
	if stopRequested() {
		return nil
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(probeTimeoutSeconds*float64(time.Second)))
	defer cancel()

	enabled, err := requestProbe(runCtx, client, baseURL, provider, req, mode, true)
	if err != nil {
		return httpErrorAttempt(mode, err, stopRequested)
	}
	if enabled == nil || stopRequested() {
		return nil
	}
	disabled, err := requestProbe(runCtx, client, baseURL, provider, req, mode, false)
	if err != nil {
		return httpErrorAttempt(mode, err, stopRequested)
	}
	if disabled == nil {
		return nil
	}
	if reason := compareObservations(*enabled, *disabled); reason != "" {
		return &Attempt{Mode: mode, Status: "inconclusive", Message: reason}
	}
	return &Attempt{Mode: mode, Status: "matched", Message: "开启有思考、关闭无思考，已验证"}
}

func httpErrorAttempt(mode Mode, err error, stopRequested func() bool) *Attempt {
	var httpErr *contract.HTTPStatusError
	if errors.As(err, &httpErr) {
		code := httpErr.StatusCode
		message := fmt.Sprintf("上游拒绝此参数模式（HTTP %d）", code)
		switch code {
		case 401, 403:
			message = fmt.Sprintf("提供商鉴权失败（HTTP %d），请检查密钥和权限", code)
		case 429:
			message = "提供商限流或额度不足（HTTP 429），已停止测试"
		case 404:
			message = "提供商接口或模型不存在（HTTP 404），请检查地址和模型标识"
		}
		if code != 400 && code != 422 {
			stopRequested()
		}
		return &Attempt{Mode: mode, Status: "rejected", Message: message}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return &Attempt{Mode: mode, Status: "inconclusive", Message: "测试请求超时，已停止测试"}
	}
	return &Attempt{Mode: mode, Status: "inconclusive", Message: "连接提供商失败，已停止测试"}
}

func compareObservations(enabled, disabled probeObservation) string {
	if !enabled.complete || !disabled.complete || strings.TrimSpace(enabled.text) == "" || strings.TrimSpace(disabled.text) == "" ||
		enabled.refused || disabled.refused {
		return "测试未得到完整文本答复，无法确认开关效果（可能输出截断或被拒绝）"
	}
	if !enabled.reasoning {
		return "开启时未返回可验证的思考内容或用量，无法确认此参数有效"
	}
	if disabled.reasoning {
		return "关闭后仍返回思考内容或用量，参数可能被忽略或模型不支持关闭"
	}
	return ""
}

func buildProbeBody(extraParams map[string]any, mode Mode, enabled bool, clientType string) map[string]any {
	_, _, body := model_client.SplitChatCompletionsExtraParams(extraParams)
	merged := deepCopyMap(body)
	for key := range thinkingKeys {
		delete(merged, key)
	}
	for key := range controlledKeys {
		delete(merged, key)
	}
	if reasoning, ok := merged["reasoning"].(map[string]any); ok {
		delete(reasoning, "effort")
		if len(reasoning) == 0 {
			delete(merged, "reasoning")
		}
	} else {
		delete(merged, "reasoning")
	}
	switch mode {
	case ModeThinkingType:
		merged["thinking"] = map[string]any{"type": ternary(enabled, "enabled", "disabled")}
	case ModeEnableThinking:
		merged["enable_thinking"] = enabled
	case ModeReasoningEffortNested:
		reasoning := map[string]any{}
		if existing, ok := body["reasoning"].(map[string]any); ok {
			reasoning = deepCopyMap(existing)
		}
		reasoning["effort"] = ternary(enabled, "high", "none")
		merged["reasoning"] = reasoning
	default:
		merged["reasoning_effort"] = ternary(enabled, "high", "off")
	}
	if clientType == "openai_responses" {
		merged["max_output_tokens"] = probeMaxTokens
		merged["store"] = false
	} else {
		tokenKey := "max_tokens"
		if _, ok := body["max_completion_tokens"]; ok {
			tokenKey = "max_completion_tokens"
		}
		merged[tokenKey] = probeMaxTokens
	}
	return merged
}

func requestProbe(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	provider maibotcfg.APIProvider,
	req Request,
	mode Mode,
	enabled bool,
) (*probeObservation, error) {
	extraBody := buildProbeBody(req.ExtraParams, mode, enabled, provider.ClientType)
	headers, query, _ := model_client.SplitChatCompletionsExtraParams(req.ExtraParams)
	if provider.ClientType == "openai_responses" {
		return postResponsesProbe(ctx, client, baseURL, provider, req, extraBody, headers, query)
	}
	return postChatProbe(ctx, client, baseURL, provider, req, extraBody, headers, query)
}

func postChatProbe(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	provider maibotcfg.APIProvider,
	req Request,
	extraBody map[string]any,
	extraHeaders map[string]string,
	extraQuery map[string]string,
) (*probeObservation, error) {
	payload := map[string]any{
		"model":    req.ModelIdentifier,
		"messages": []map[string]any{{"role": "user", "content": probePrompt}},
		"stream":   req.ForceStreamMode,
	}
	for key, value := range extraBody {
		payload[key] = value
	}
	if req.ForceStreamMode {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	url := contract.NormalizeOpenAIBaseURL(baseURL) + "/chat/completions"
	raw, err := doProbePOST(ctx, client, url, payload, extraHeaders, extraQuery, req.ForceStreamMode)
	if err != nil {
		var httpErr *contract.HTTPStatusError
		if errors.As(err, &httpErr) && httpErr.StatusCode == 400 {
			if _, hasLegacy := extraBody["max_tokens"]; hasLegacy {
				msg := strings.ToLower(httpErr.Message)
				if strings.Contains(msg, "max_tokens") && strings.Contains(msg, "max_completion_tokens") {
					delete(extraBody, "max_tokens")
					extraBody["max_completion_tokens"] = probeMaxTokens
					payload = map[string]any{
						"model": req.ModelIdentifier, "messages": []map[string]any{{"role": "user", "content": probePrompt}},
						"stream": req.ForceStreamMode,
					}
					for key, value := range extraBody {
						payload[key] = value
					}
					if req.ForceStreamMode {
						payload["stream_options"] = map[string]any{"include_usage": true}
					}
					raw, err = doProbePOST(ctx, client, url, payload, extraHeaders, extraQuery, req.ForceStreamMode)
				}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if req.ForceStreamMode {
		return readChatStreamObservation(raw)
	}
	var decoded map[string]any
	if err := sonic.Unmarshal(raw, &decoded); err != nil {
		return nil, &contract.ParseError{Message: "解析 Chat 响应失败", Err: err}
	}
	obs := readChatResponse(decoded)
	return &obs, nil
}

func postResponsesProbe(
	ctx context.Context,
	client *http.Client,
	baseURL string,
	provider maibotcfg.APIProvider,
	req Request,
	extraBody map[string]any,
	extraHeaders map[string]string,
	extraQuery map[string]string,
) (*probeObservation, error) {
	payload := map[string]any{
		"model":  req.ModelIdentifier,
		"input":  probePrompt,
		"stream": req.ForceStreamMode,
	}
	for key, value := range extraBody {
		payload[key] = value
	}
	url := contract.NormalizeOpenAIBaseURL(baseURL) + model_client.ResponsesEndpoint
	raw, err := doProbePOST(ctx, client, url, payload, extraHeaders, extraQuery, req.ForceStreamMode)
	if err != nil {
		return nil, err
	}
	if req.ForceStreamMode {
		return readResponsesStreamObservation(raw)
	}
	var decoded map[string]any
	if err := sonic.Unmarshal(raw, &decoded); err != nil {
		return nil, &contract.ParseError{Message: "解析 Responses 响应失败", Err: err}
	}
	obs := readResponsesResponse(decoded)
	return &obs, nil
}

func doProbePOST(
	ctx context.Context,
	client *http.Client,
	url string,
	payload map[string]any,
	extraHeaders map[string]string,
	extraQuery map[string]string,
	stream bool,
) ([]byte, error) {
	body, err := sonic.Marshal(payload)
	if err != nil {
		return nil, err
	}
	reqURL := url
	if len(extraQuery) > 0 {
		parts := make([]string, 0, len(extraQuery))
		for k, v := range extraQuery {
			parts = append(parts, fmt.Sprintf("%s=%s", k, v))
		}
		if strings.Contains(reqURL, "?") {
			reqURL += "&" + strings.Join(parts, "&")
		} else {
			reqURL += "?" + strings.Join(parts, "&")
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	for key, value := range extraHeaders {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &contract.NetworkError{Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &contract.NetworkError{Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &contract.HTTPStatusError{StatusCode: resp.StatusCode, Message: string(raw), Op: "thinking_probe"}
	}
	return raw, nil
}

func readChatStreamObservation(raw []byte) (*probeObservation, error) {
	observation := probeObservation{}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if err := sonic.UnmarshalString(data, &chunk); err != nil {
			continue
		}
		part := readChatResponse(chunk)
		observation.text += part.text
		observation.reasoning = observation.reasoning || part.reasoning
		observation.complete = observation.complete || part.complete
		observation.refused = observation.refused || part.refused
	}
	observation.complete = observation.complete && !observation.refused
	return &observation, nil
}

func readResponsesStreamObservation(raw []byte) (*probeObservation, error) {
	observation := probeObservation{}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var event map[string]any
		if err := sonic.UnmarshalString(data, &event); err != nil {
			continue
		}
		eventType, _ := event["type"].(string)
		switch eventType {
		case "response.completed", "response.incomplete", "response.failed":
			resp, _ := event["response"].(map[string]any)
			completed := readResponsesResponse(resp)
			completed.reasoning = completed.reasoning || observation.reasoning
			completed.refused = completed.refused || observation.refused
			completed.complete = completed.complete && !completed.refused
			observation = completed
		case "response.refusal.delta":
			observation.refused = true
			observation.complete = false
		case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			if delta, ok := event["delta"].(string); ok && strings.TrimSpace(delta) != "" {
				observation.reasoning = true
			}
		}
	}
	return &observation, nil
}

func readChatResponse(payload map[string]any) probeObservation {
	choices, _ := payload["choices"].([]any)
	if len(choices) == 0 {
		return probeObservation{reasoning: hasReasoningTokens(payload["usage"])}
	}
	choice, _ := choices[0].(map[string]any)
	message, _ := choice["message"].(map[string]any)
	if message == nil {
		message, _ = choice["delta"].(map[string]any)
	}
	if message == nil {
		return probeObservation{}
	}
	finishReason, _ := choice["finish_reason"].(string)
	refusal := message["refusal"] != nil && message["refusal"] != false && message["refusal"] != ""
	return probeObservation{
		text:       textContent(message["content"]),
		reasoning:  hasReasoningText(message) || hasReasoningTokens(payload["usage"]),
		complete:   finishReason == "stop" && !refusal,
		refused:    refusal,
	}
}

func readResponsesResponse(payload map[string]any) probeObservation {
	if payload == nil {
		return probeObservation{}
	}
	status, _ := payload["status"].(string)
	observation := probeObservation{
		reasoning: hasReasoningTokens(payload["usage"]),
		complete:  status == "completed" && payload["error"] == nil,
	}
	output, _ := payload["output"].([]any)
	for _, item := range output {
		block, _ := item.(map[string]any)
		if block == nil {
			continue
		}
		blockType, _ := block["type"].(string)
		if blockType == "message" {
			observation.text += textContent(block["content"])
			if content, ok := block["content"].([]any); ok {
				for _, part := range content {
					p, _ := part.(map[string]any)
					if p != nil && p["type"] == "refusal" {
						observation.complete = false
						observation.refused = true
					}
				}
			}
		} else if blockType == "reasoning" {
			for _, field := range []string{"summary", "content"} {
				parts, _ := block[field].([]any)
				for _, part := range parts {
					p, _ := part.(map[string]any)
					if p != nil {
						if text, ok := p["text"].(string); ok && strings.TrimSpace(text) != "" {
							observation.reasoning = true
						}
					}
				}
			}
		}
	}
	return observation
}

func hasReasoningTokens(usage any) bool {
	usageMap, ok := usage.(map[string]any)
	if !ok {
		return false
	}
	for _, key := range []string{"completion_tokens_details", "output_tokens_details"} {
		details, _ := usageMap[key].(map[string]any)
		if details == nil {
			continue
		}
		count, _ := details["reasoning_tokens"].(float64)
		if count > 0 {
			return true
		}
	}
	return false
}

func hasReasoningText(message map[string]any) bool {
	for _, key := range []string{"reasoning_content", "reasoning"} {
		if text, ok := message[key].(string); ok && strings.TrimSpace(text) != "" {
			return true
		}
	}
	details, _ := message["reasoning_details"].([]any)
	for _, detail := range details {
		d, _ := detail.(map[string]any)
		if d == nil {
			continue
		}
		for _, key := range []string{"text", "summary"} {
			if text, ok := d[key].(string); ok && strings.TrimSpace(text) != "" {
				return true
			}
		}
	}
	return false
}

func textContent(content any) string {
	switch value := content.(type) {
	case string:
		return value
	case []any:
		var b strings.Builder
		for _, part := range value {
			block, _ := part.(map[string]any)
			if block == nil {
				continue
			}
			partType, _ := block["type"].(string)
			if partType == "text" || partType == "output_text" {
				if text, ok := block["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

func newProbeHTTPClient(provider maibotcfg.APIProvider, extraParams map[string]any) (*http.Client, string, error) {
	cfg := model_client.ModelConfig{
		BaseURL:         provider.BaseUrl,
		APIKey:          provider.ApiKey,
		ClientType:      provider.ClientType,
		AuthType:        provider.AuthType,
		AuthHeaderName:  provider.AuthHeaderName,
		AuthHeaderPrefix: provider.AuthHeaderPrefix,
		AuthQueryName:   provider.AuthQueryName,
		DefaultHeaders:  provider.DefaultHeaders,
		DefaultQuery:    provider.DefaultQuery,
		Organization:    fmt.Sprint(provider.Organization),
		Project:         fmt.Sprint(provider.Project),
		ExtraParams:     extraParams,
	}
	if provider.AuthHeaderPrefixSet {
		cfg.AuthHeaderPrefixSet = true
	}
	baseURL, err := networksecurity.ValidatePublicURL(contract.NormalizeOpenAIBaseURL(cfg.BaseURL), networksecurity.Options{
		RequirePublicNetwork: false,
	})
	if err != nil {
		return nil, "", err
	}
	auth := contract.BuildOpenAICompatAuth(cfg)
	transport := contract.NewProviderTransport(http.DefaultTransport, auth)
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return client, baseURL, nil
}

func deepCopyMap(source map[string]any) map[string]any {
	if source == nil {
		return map[string]any{}
	}
	raw, _ := json.Marshal(source)
	var copy map[string]any
	_ = json.Unmarshal(raw, &copy)
	if copy == nil {
		copy = map[string]any{}
	}
	return copy
}

func ternary[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}