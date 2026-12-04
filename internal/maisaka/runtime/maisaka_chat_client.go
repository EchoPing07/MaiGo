package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"MaiGo/internal/chat/replyer"
	"MaiGo/internal/common/reasoningtrace"
	"MaiGo/internal/llm_models"
	modelclient "MaiGo/internal/llm_models/model_client"
	"MaiGo/internal/maisaka"
	"MaiGo/internal/maisaka/builtin_tool"
	maisakactx "MaiGo/internal/maisaka/context"
	"MaiGo/internal/maisaka/display"
	"MaiGo/internal/maisaka/focus"
	"MaiGo/internal/plugin_runtime/hostports"
	"MaiGo/internal/prompt"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"go.uber.org/zap"
)

// maisakaChatClient 把 Maisaka 对话循环的请求落到真实模型客户端
type maisakaChatClient struct {
	model             model.AgenticModel
	modelName         string
	modelErr          error
	saveReasoning     bool
	keepPreviewBase64 bool
}

// Chat 执行一次 Planner 模型请求并把原生响应投影回 Maisaka 结构
func (c *maisakaChatClient) Chat(ctx context.Context, request maisaka.ChatRequest) (maisaka.ChatResponse, error) {
	if c != nil && c.modelErr != nil {
		return maisaka.ChatResponse{}, fmt.Errorf("Maisaka Planner 模型未就绪: %w", c.modelErr)
	}
	if c == nil || c.model == nil {
		return maisaka.ChatResponse{}, fmt.Errorf("Maisaka ChatClient 缺少可用的模型客户端")
	}
	interruptCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if request.InterruptFlag != nil {
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-request.InterruptFlag:
				cancel()
			case <-done:
			}
		}()
	}
	ctx = interruptCtx
	maxImageSide := request.MaxImageSide
	if maxImageSide <= 0 {
		maxImageSide = 512
	}
	messages := maisakaItemsToAgenticMessages(request.Items, maxImageSide)
	if len(messages) == 0 {
		return maisaka.ChatResponse{}, fmt.Errorf("Maisaka ChatClient 请求没有可发送的消息")
	}
	options := make([]model.Option, 0, 2)
	if request.Temperature != nil {
		options = append(options, model.WithTemperature(*request.Temperature))
	}
	if len(request.Tools) > 0 {
		toolInfos, err := maisakaToolInfos(request.Tools)
		if err != nil {
			return maisaka.ChatResponse{}, err
		}
		if len(toolInfos) > 0 {
			options = append(options, model.WithTools(toolInfos))
		}
	}
	if request.ResponseFormat != nil {
		if format, ok := request.ResponseFormat.(string); !ok || strings.TrimSpace(format) != "" {
			ctx = llm.WithResponseFormat(ctx, request.ResponseFormat)
		}
	}
	ctx = llm.WithModelUsageMetadata(ctx, request.ModelTaskName, request.RequestKind, request.SessionID)
	ctx, selection := llm.WithSuccessfulModel(ctx)
	started := time.Now()
	var reply *schema.AgenticMessage
	var err error
	if request.Stream {
		reply, err = c.streamResponse(ctx, messages, options, request.InterruptFlag)
	} else {
		reply, err = c.model.Generate(ctx, messages, options...)
		if plannerInterruptRequested(request.InterruptFlag) {
			return maisaka.ChatResponse{}, maisaka.ErrPlannerInterrupted
		}
	}
	if err != nil {
		if errors.Is(err, maisaka.ErrPlannerInterrupted) {
			return maisaka.ChatResponse{}, err
		}
		return maisaka.ChatResponse{}, fmt.Errorf("Maisaka Planner 模型调用失败: %w", err)
	}
	response := maisakaResponseFromAgentic(reply)
	response.ModelName = c.modelName
	if selection != nil {
		if name := strings.TrimSpace(selection.Name); name != "" {
			response.ModelName = name
		}
		if selection.Client != nil {
			response.RequestClient = &maisakaChatClient{
				model:             selection.Client,
				modelName:         response.ModelName,
				saveReasoning:     c.saveReasoning,
				keepPreviewBase64: c.keepPreviewBase64,
			}
		}
	}
	if c.saveReasoning && request.RequestKind == "planner" {
		c.savePlannerPreview(ctx, request.SessionID, response.ModelName, messages, reply, time.Since(started))
	}
	return response, nil
}

// savePlannerPreview 落盘 Planner 发给模型的内容，沿用推理记录的图片保留设置。
func (c *maisakaChatClient) savePlannerPreview(ctx context.Context, sessionID, modelName string, messages []*schema.AgenticMessage, reply *schema.AgenticMessage, elapsed time.Duration) {
	if llm.RequestSnapshotsSuppressed(ctx) {
		return
	}
	if strings.TrimSpace(modelName) == "" {
		modelName = c.modelName
	}
	requestItems, err := modelclient.ContextItemsFromMessages(messages)
	if err != nil {
		zap.L().Warn("生成 Planner 请求预览失败", zap.Error(err))
		return
	}
	outputItems, err := modelclient.ContextItemsFromMessages([]*schema.AgenticMessage{reply})
	if err != nil {
		zap.L().Warn("生成 Planner 响应预览失败", zap.Error(err))
		return
	}
	if !c.keepPreviewBase64 {
		for _, items := range [][]llm.ContextItem{requestItems, outputItems} {
			for _, item := range items {
				for index := range item.Parts {
					item.Parts[index].ImageBase64 = ""
					item.Parts[index].Media = nil
				}
			}
		}
	}
	payload, err := sonic.Marshal(map[string]any{
		"schema_version": 6,
		"request":        map[string]any{"kind": "planner"},
		"metadata":       map[string]any{"model_name": modelName, "duration_ms": elapsed.Milliseconds()},
		"request_items":  llm.SerializeContextItemsSnapshot(requestItems),
		"output_items":   llm.SerializeContextItemsSnapshot(outputItems),
	})
	if err != nil {
		zap.L().Warn("序列化 Planner 预览失败", zap.Error(err))
		return
	}
	if _, err := display.DefaultPromptPreviewLogger().SavePreviewFileWithTrace(sessionID, "planner", string(payload), nil, nil, reasoningtrace.TraceID(ctx)); err != nil {
		zap.L().Warn("保存 Planner 预览失败", zap.Error(err))
	}
}

// streamResponse 走 eino 流并累积整条响应；打断时保留已收到的原始片段
func (c *maisakaChatClient) streamResponse(ctx context.Context, messages []*schema.AgenticMessage, options []model.Option, interruptFlag <-chan struct{}) (*schema.AgenticMessage, error) {
	sink := &llm.StreamPartialSink{}
	reader, err := c.model.Stream(llm.WithStreamPartialSink(ctx, sink), messages, options...)
	if err != nil {
		if plannerInterruptRequested(interruptFlag) {
			return nil, interruptedSinkError(sink)
		}
		return nil, err
	}
	defer reader.Close()
	chunks := make([]*schema.AgenticMessage, 0, 8)
	for {
		message, recvErr := reader.Recv()
		if recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				break
			}
			if plannerInterruptRequested(interruptFlag) {
				return nil, interruptedSinkError(sink)
			}
			return nil, recvErr
		}
		if message != nil {
			chunks = append(chunks, message)
		}
	}
	reply, err := schema.ConcatAgenticMessages(chunks)
	if err != nil {
		return nil, err
	}
	if reply == nil {
		return nil, fmt.Errorf("Maisaka Planner 流式响应为空")
	}
	// 与 await_task_with_interrupt 一致：同时完成时优先中断
	if plannerInterruptRequested(interruptFlag) {
		return nil, interruptedSinkError(sink)
	}
	return reply, nil
}

// interruptedSinkError 把底层流记录的未完成片段转换成 Planner 打断错误
func interruptedSinkError(sink *llm.StreamPartialSink) error {
	var partial *maisaka.InterruptedStreamOutput
	if snapshot := sink.Snapshot(); snapshot != nil {
		calls := make([]maisaka.InterruptedToolCall, 0, len(snapshot.ToolCalls))
		for _, call := range snapshot.ToolCalls {
			calls = append(calls, maisaka.InterruptedToolCall{Name: call.Name, Arguments: call.Arguments})
		}
		partial = &maisaka.InterruptedStreamOutput{
			Reasoning: snapshot.Reasoning,
			Content:   snapshot.Content,
			ToolCalls: calls,
			ModelName: snapshot.ModelName,
		}
	}
	return &maisaka.PlannerInterruptError{Partial: partial}
}

func plannerInterruptRequested(flag <-chan struct{}) bool {
	if flag == nil {
		return false
	}
	select {
	case <-flag:
		return true
	default:
		return false
	}
}

func maisakaItemsToAgenticMessages(items []maisaka.ContextItem, maxImageSide int) []*schema.AgenticMessage {
	messages := make([]*schema.AgenticMessage, 0, len(items))
	for _, item := range items {
		text := strings.TrimSpace(item.Text)
		switch item.Role {
		case maisaka.RoleSystem:
			if text != "" {
				messages = append(messages, schema.SystemAgenticMessage(text))
			}
		case maisaka.RoleAssistant:
			blocks := make([]*schema.ContentBlock, 0, len(item.ToolCalls)+1)
			if text != "" {
				blocks = append(blocks, schema.NewContentBlock(&schema.AssistantGenText{Text: item.Text}))
			}
			blocks = append(blocks, maisakaItemMediaBlocks(item, true, maxImageSide)...)
			for _, call := range item.ToolCalls {
				blocks = append(blocks, schema.NewContentBlock(&schema.FunctionToolCall{
					CallID:    call.CallID,
					Name:      call.Name,
					Arguments: encodeToolArguments(call.Arguments),
				}))
			}
			if len(blocks) == 0 {
				continue
			}
			messages = append(messages, &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant, ContentBlocks: blocks})
		case maisaka.RoleTool:
			blocks := []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolResult{
				CallID: item.ToolCallID,
				Name:   item.ToolName,
				Content: []*schema.FunctionToolResultContentBlock{{
					Type: schema.FunctionToolResultContentBlockTypeText,
					Text: &schema.UserInputText{Text: item.Text},
				}},
			})}
			messages = append(messages, &schema.AgenticMessage{Role: schema.AgenticRoleTypeUser, ContentBlocks: blocks})
		default:
			blocks := make([]*schema.ContentBlock, 0, 1)
			if text != "" {
				blocks = append(blocks, schema.NewContentBlock(&schema.UserInputText{Text: item.Text}))
			}
			blocks = append(blocks, maisakaItemMediaBlocks(item, false, maxImageSide)...)
			if len(blocks) == 0 {
				continue
			}
			messages = append(messages, &schema.AgenticMessage{Role: schema.AgenticRoleTypeUser, ContentBlocks: blocks})
		}
	}
	return messages
}

// maisakaEmojiMaxSide 表情包上下文最大边，对齐 emoji_image_cache 的 256
const maisakaEmojiMaxSide = 256

// maisakaItemMediaBlocks 把已开启视觉且可内联的图片/表情投影为多模态内容块
func maisakaItemMediaBlocks(item maisaka.ContextItem, assistant bool, maxImageSide int) []*schema.ContentBlock {
	if !item.Visual || (len(item.Images) == 0 && len(item.Emojis) == 0) {
		return nil
	}
	blocks := make([]*schema.ContentBlock, 0, len(item.Images)+len(item.Emojis))
	for _, image := range item.Images {
		if block := maisakaMediaContentBlock(image, assistant, maxImageSide); block != nil {
			blocks = append(blocks, block)
		}
	}
	for _, emoji := range item.Emojis {
		if block := maisakaMediaContentBlock(emoji, assistant, maisakaEmojiMaxSide); block != nil {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

func maisakaMediaContentBlock(component maisaka.ImageComponent, assistant bool, maxSide int) *schema.ContentBlock {
	encoded, mime, ok := maisaka.ImageComponentPayload(component)
	if !ok {
		return nil
	}
	if maxSide > 0 {
		if scaled, scaledMime, scaledOK := replyer.TranscodeContextImage(encoded, maxSide); scaledOK {
			encoded = scaled
			mime = scaledMime
		}
	}
	if assistant {
		return schema.NewContentBlock(&schema.AssistantGenImage{Base64Data: encoded, MIMEType: mime})
	}
	return schema.NewContentBlock(&schema.UserInputImage{Base64Data: encoded, MIMEType: mime})
}

func parseToolArguments(raw string) map[string]any {
	arguments := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return arguments
	}
	if err := sonic.UnmarshalString(raw, &arguments); err != nil {
		return map[string]any{}
	}
	return arguments
}

func encodeToolArguments(arguments map[string]any) string {
	if len(arguments) == 0 {
		return "{}"
	}
	encoded, err := sonic.ConfigStd.MarshalToString(arguments)
	if err != nil {
		return "{}"
	}
	return encoded
}

func maisakaToolInfos(tools []maisaka.ToolSpec) ([]*schema.ToolInfo, error) {
	infos := make([]*schema.ToolInfo, 0, len(tools))
	for _, spec := range tools {
		if strings.TrimSpace(spec.Name) == "" {
			continue
		}
		parameters := spec.Parameters
		if len(parameters) == 0 {
			parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		encoded, err := sonic.ConfigStd.Marshal(parameters)
		if err != nil {
			return nil, fmt.Errorf("编码工具 %s 参数结构失败: %w", spec.Name, err)
		}
		parsed := &jsonschema.Schema{}
		if err := sonic.Unmarshal(encoded, parsed); err != nil {
			return nil, fmt.Errorf("解析工具 %s 参数结构失败: %w", spec.Name, err)
		}
		infos = append(infos, &schema.ToolInfo{
			Name:        spec.Name,
			Desc:        spec.Description,
			ParamsOneOf: schema.NewParamsOneOfByJSONSchema(parsed),
		})
	}
	return infos, nil
}

func maisakaResponseFromAgentic(reply *schema.AgenticMessage) maisaka.ChatResponse {
	response := maisaka.ChatResponse{}
	if reply == nil {
		return response
	}
	var text strings.Builder
	var reasoning strings.Builder
	for _, block := range reply.ContentBlocks {
		if block == nil {
			continue
		}
		switch block.Type {
		case schema.ContentBlockTypeAssistantGenText:
			if block.AssistantGenText != nil {
				text.WriteString(block.AssistantGenText.Text)
			}
		case schema.ContentBlockTypeReasoning:
			if block.Reasoning != nil {
				reasoning.WriteString(block.Reasoning.Text)
			}
		case schema.ContentBlockTypeFunctionToolCall:
			call := block.FunctionToolCall
			if call == nil {
				continue
			}
			arguments := map[string]any{}
			if strings.TrimSpace(call.Arguments) != "" {
				if err := sonic.UnmarshalString(call.Arguments, &arguments); err != nil {
					return maisaka.ChatResponse{}
				}
			}
			response.ToolCalls = append(response.ToolCalls, maisaka.ToolCall{
				CallID:        call.CallID,
				Name:          call.Name,
				Arguments:     arguments,
				FromReasoning: toolCallFromReasoning(block),
				ExtraContent:  cloneBlockExtra(block),
			})
		}
	}
	response.Content = strings.TrimSpace(text.String())
	response.Reasoning = strings.TrimSpace(reasoning.String())
	response.NativeToolCalls = extractNativeToolSummaries(reply.ContentBlocks)
	if reply.ResponseMeta != nil && reply.ResponseMeta.TokenUsage != nil {
		usage := reply.ResponseMeta.TokenUsage
		response.Usage = maisaka.ChatUsage{
			PromptTokens:     usage.PromptTokens,
			CompletionTokens: usage.CompletionTokens,
			CacheHitTokens:   usage.PromptTokenDetails.CachedTokens,
			CacheMissTokens:  usage.PromptTokens - usage.PromptTokenDetails.CachedTokens,
		}
	}
	return response
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// replyerGeneratorConfig 由实例配置构造 replyer 提示词参数
func (a *Agent) replyerGeneratorConfig(isGroup bool) replyer.GeneratorConfig {
	cfg := replyer.GeneratorConfig{IsGroupChat: &isGroup, PromptLocale: prompt.InitialLocale()}
	bot := a.instanceBotConfig()
	if bot == nil {
		if a != nil {
			cfg.BotName = a.botName()
		}
		return cfg
	}
	cfg.BotName = firstNonEmptyString(strings.TrimSpace(bot.Bot.Nickname), a.botName())
	cfg.BotAliases = append([]string(nil), bot.Bot.AliasNames...)
	cfg.Personality = strings.TrimSpace(bot.Personality.Personality)
	cfg.ReplyStyle = strings.TrimSpace(bot.Personality.ReplyStyle)
	cfg.MultipleReplyStyles = append([]string(nil), bot.Personality.MultipleReplyStyle...)
	cfg.MultipleProbability = bot.Personality.MultipleProbability
	cfg.GroupChatPrompt = strings.TrimSpace(bot.Chat.ReplyStyle.GroupChatPrompt)
	cfg.PrivateChatPrompt = strings.TrimSpace(bot.Chat.ReplyStyle.PrivateChatPrompts)
	cfg.SuperCreativeMode = bot.Experimental.SuperCreativeMode
	cfg.SuperCreativeLanguage = replyer.CreativeLanguage(bot.Experimental.SuperCreativeLanguage)
	cfg.SaveReasoning = bot.Debug.SaveMaisakaReasoning
	cfg.GeminiReplyCompatibility = bot.Debug.GeminiReplyCompatibility
	cfg.KeepPreviewBase64 = bot.Debug.KeepPromptPreviewJsonBase64
	return cfg
}

// replyerHistoryMessages 把 Maisaka 历史投影为 replyer 可渲染的聊天记录
func replyerHistoryMessages(history []maisaka.ContextMessage) []replyer.ChatMessage {
	out := make([]replyer.ChatMessage, 0, len(history))
	for _, message := range history {
		if !replyerHistoryMessageAllowed(message) {
			continue
		}
		if strings.TrimSpace(message.Content) == "" && len(message.Images) == 0 && len(message.Emojis) == 0 {
			continue
		}
		role := "user"
		if message.Role == maisaka.RoleAssistant {
			role = "assistant"
		}
		sourceKind := message.Source
		if sourceKind == "" {
			if message.Role == maisaka.RoleUser {
				sourceKind = "user"
			} else {
				sourceKind = "assistant"
			}
		}
		parts := replyerMessageParts(message)
		renderedContent := replyerRenderedContent(message, parts)
		out = append(out, replyer.ChatMessage{
			Role:        role,
			MessageID:   message.MessageID,
			IsNotify:    message.MetadataBool("is_notify"),
			SourceKind:  sourceKind,
			IsBotSelf:   message.Role == maisaka.RoleAssistant || message.Source == maisaka.SourceGuidedReply,
			SenderName:  firstNonEmptyString(message.MetadataString("sender_name"), message.MetadataString("nickname"), message.UserID),
			SenderID:    message.UserID,
			Platform:    message.Platform,
			Timestamp:   message.Timestamp,
			Content:     renderedContent,
			VisibleText: strings.TrimSpace(message.VisibleText),
			Parts:       parts,
			Images:      replyerMessageImages(message),
			Quotes:      replyerQuotes(message),
		})
	}
	return out
}

var (
	replyerPlannerTagPattern = regexp.MustCompile(`(?is)^(?:.*?\n)?<message\b[^>]*>\s*`)
	replyerMediaTokenPattern = regexp.MustCompile(`\[(图片|表情包)(?::[0-9a-fA-F]{6,12}(?:\(已收藏\))?)?\]`)
)

// replyerHistoryContent 返回 replyer 使用的纯净正文：
// 优先取无回复前导的 visible_body / visible_text，回退时剥离 Planner <message ...> 与内联引用前导。
func replyerHistoryContent(message maisaka.ContextMessage) string {
	if body := strings.TrimSpace(message.MetadataString("visible_body")); body != "" {
		return stripInlineReplyMarker(body, message.MetadataString("quote_content"))
	}
	if visible := strings.TrimSpace(message.VisibleText); visible != "" {
		if _, body := maisakactx.ParseSpeakerContent(visible); strings.TrimSpace(body) != "" {
			return stripInlineReplyMarker(strings.TrimSpace(body), message.MetadataString("quote_content"))
		}
	}
	content := strings.TrimSpace(message.Content)
	if strings.Contains(strings.ToLower(content), "<message") {
		content = strings.TrimSpace(replyerPlannerTagPattern.ReplaceAllString(content, ""))
	}
	return stripInlineReplyMarker(content, message.MetadataString("quote_content"))
}

func stripInlineReplyMarker(body, quoteContent string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "[回复了一条消息，但原消息已无法访问]") {
		return strings.TrimSpace(strings.TrimPrefix(trimmed, "[回复了一条消息，但原消息已无法访问]"))
	}
	if strings.HasPrefix(trimmed, "[回复了一条作者未核验的消息: ") || strings.HasPrefix(trimmed, "[回复了") {
		if quote := strings.TrimSpace(quoteContent); quote != "" {
			if idx := strings.Index(trimmed, ": "+quote+"]"); idx >= 0 {
				return strings.TrimSpace(trimmed[idx+len(": "+quote+"]"):])
			}
		}
	}
	return trimmed
}

func replyerRenderedContent(message maisaka.ContextMessage, parts []replyer.MessagePart) string {
	if len(message.Images) == 0 && len(message.Emojis) == 0 {
		return replyerHistoryContent(message)
	}
	// 带媒体消息优先按结构化 Parts 渲染，避免在非视觉模式留下 [图片:hash]
	rendered := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part.Kind {
		case replyer.PartText:
			if trimmed := strings.TrimSpace(part.Text); trimmed != "" {
				rendered = append(rendered, trimmed)
			}
		case replyer.PartImage:
			rendered = append(rendered, firstNonEmptyString(strings.TrimSpace(part.Description), "[图片，识别中.....]"))
		case replyer.PartEmoji:
			rendered = append(rendered, firstNonEmptyString(strings.TrimSpace(part.Description), "[表情包]"))
		}
	}
	return strings.TrimSpace(strings.Join(rendered, " "))
}

// replyerHistoryMessageAllowed 对齐 _is_replyer_filtered_history_message：
// 只保留真实收发消息与 bot 自身写回，排除工具结果、参考、压缩摘要等内部上下文
func replyerHistoryMessageAllowed(message maisaka.ContextMessage) bool {
	if message.Role != maisaka.RoleUser && message.Role != maisaka.RoleAssistant {
		return false
	}
	if message.MetadataBool("is_notify") {
		return false
	}
	switch message.Source {
	case "", maisaka.SourceUser, maisaka.SourceGuidedReply:
		return true
	default:
		return false
	}
}

// replyerMessageParts 保留文本在前、媒体在后的顺序，同时剔除正文中的原始 [图片:hash]/[表情包:hash] 占位避免视觉模式下重复。
func replyerMessageParts(message maisaka.ContextMessage) []replyer.MessagePart {
	body := replyerHistoryContent(message)
	if len(message.Images) > 0 || len(message.Emojis) > 0 {
		body = strings.TrimSpace(replyerMediaTokenPattern.ReplaceAllString(body, ""))
	}
	parts := make([]replyer.MessagePart, 0, len(message.Images)+len(message.Emojis)+1)
	if body != "" {
		parts = append(parts, replyer.MessagePart{Kind: replyer.PartText, Text: body})
	}
	for _, image := range message.Images {
		parts = append(parts, replyerMediaPart(replyer.PartImage, image))
	}
	for _, emoji := range message.Emojis {
		parts = append(parts, replyerMediaPart(replyer.PartEmoji, emoji))
	}
	return parts
}

// replyerMediaPart 统一归一化图片/表情的内联内容与格式；无法内联时保留描述供文本回退
func replyerMediaPart(kind replyer.MessagePartKind, component maisaka.ImageComponent) replyer.MessagePart {
	part := replyer.MessagePart{
		Kind:                 kind,
		ImageFormat:          strings.TrimSpace(component.Format),
		ImageBase64:          strings.TrimSpace(component.MediaRef),
		ImageRecognitionHash: component.RecognitionHash,
		Description:          strings.TrimSpace(component.Description),
	}
	if strings.HasPrefix(part.ImageBase64, maisaka.DeferredMediaMarkerPrefix) {
		return part
	}
	if encoded, mime, ok := maisaka.ImageComponentPayload(component); ok {
		part.ImageBase64 = encoded
		if part.ImageFormat == "" {
			part.ImageFormat = mime
		}
	}
	return part
}

func replyerMessageImages(message maisaka.ContextMessage) []replyer.MessageImage {
	if len(message.Images) == 0 {
		return nil
	}
	out := make([]replyer.MessageImage, 0, len(message.Images))
	for _, image := range message.Images {
		entry := replyer.MessageImage{Format: strings.TrimSpace(image.Format), Base64: strings.TrimSpace(image.MediaRef)}
		if strings.HasPrefix(entry.Base64, maisaka.DeferredMediaMarkerPrefix) {
			out = append(out, entry)
			continue
		}
		if encoded, mime, ok := maisaka.ImageComponentPayload(image); ok {
			entry.Base64 = encoded
			entry.Format = mime
		}
		out = append(out, entry)
	}
	return out
}

// replyerTextResult Replyer 正文及可供 reply 工具复用的监控信息
type replyerTextResult struct {
	Text          string
	MonitorDetail map[string]any
	PromptHTMLURI string
}

// generateReplyerText 用独立 Replyer 生成循环产出可见回复
func (a *Agent) generateReplyerText(ctx context.Context, plannerContent string, target *maisaka.ContextMessage, history []maisaka.ContextMessage, isGroup bool, replyToolArgs map[string]any) (string, error) {
	result, err := a.generateReplyerTextResult(ctx, plannerContent, target, history, isGroup, replyToolArgs)
	return result.Text, err
}

// generateReplyerTextResult 产出回复正文与推理记录入口，供 reply 工具监控复用
// Hook/重试/视觉开关/模型重选/表达选择/PromptBuilder 统一由 replyer.ReplyGenerator 负责
func (a *Agent) generateReplyerTextResult(ctx context.Context, plannerContent string, target *maisaka.ContextMessage, history []maisaka.ContextMessage, isGroup bool, replyToolArgs map[string]any) (replyerTextResult, error) {
	if a == nil {
		return replyerTextResult{}, fmt.Errorf("Agent 未初始化")
	}
	generation := a.currentGeneration()
	if generation == nil || generation.model == nil {
		return replyerTextResult{}, fmt.Errorf("Replyer 模型未就绪")
	}
	manager, err := prompt.NewManager()
	if err != nil {
		return replyerTextResult{}, fmt.Errorf("加载 Replyer 提示词失败: %w", err)
	}
	generatorConfig := a.replyerGeneratorConfig(isGroup)
	imageQuality := ""
	maxImageNum := 0
	if instance := a.instanceConfig(); instance != nil {
		if strings.TrimSpace(instance.Dir) != "" {
			if err := manager.LoadFromDir(prompt.CustomPromptsRoot(instance.Dir)); err != nil {
				return replyerTextResult{}, fmt.Errorf("加载自定义 Replyer 提示词失败: %w", err)
			}
		}
		imageQuality = instance.Bot.Visual.ImageQuality
		maxImageNum = instance.Bot.Visual.MaxImageNum
		generatorConfig.AttentionDriftBlock = focus.BuildAttentionDriftPromptBlock(&isGroup, prompt.InitialLocale(), instance.Bot.Experimental.GroupAttentionDrift, instance.Bot.Experimental.PrivateAttentionDrift)
	}
	builder := &replyer.PromptBuilder{
		PromptLoader:       replyer.NewPromptManagerLoader(manager),
		LocalePromptLoader: replyer.NewCreativeLocaleLoader(manager),
		Config:             generatorConfig,
		Now:                time.Now,
	}
	targetMessage := replyerTarget(target)
	reference := strings.TrimSpace(plannerContent)
	replyStyle := replyer.ToolArgString(replyToolArgs, "reply_style")
	if value := replyer.ToolArgString(replyToolArgs, "chat_anlyze"); value != "" {
		reference = value
	}
	sessionID := replyer.SessionIDFromContext(target, history)
	if tc := tools.GetToolContext(ctx); sessionID == "" && tc != nil {
		sessionID = tc.SessionID
	}
	visualBridge := a.agentVisual()
	replyerHistory := replyerHistoryMessages(history)
	req := replyer.ReplyRequest{
		History:             replyerHistory,
		Target:              targetMessage,
		ReplyReason:         strings.TrimSpace(plannerContent),
		ReplyReference:      reference,
		ReplyStyle:          replyStyle,
		ReplyToolArgs:       replyToolArgs,
		ThinkLevel:          1,
		SessionID:           sessionID,
		ImageQuality:        imageQuality,
		MaxImageNum:         maxImageNum,
		EnableVisualPlanner: visualBridge.visualPlannerEnabled(),
		ImageRecognitionRefresher: func(refreshCtx context.Context, messages []replyer.ChatMessage) int {
			return visualBridge.refreshReplyerVisualPlaceholders(refreshCtx, messages)
		},
	}
	client := newReplyerAgenticClient(a, "replyer", generation.model, generation.modelName)
	generator := replyer.NewReplyGenerator(builder, client)
	generator.Hooks = hostports.ReplyerHookInvoker{}
	generator.Expressions = replyer.LearnersExpressionSelector{}
	generator.LLMFactory = a.replyerLLMFactory(ctx, client)
	success, result := generator.GenerateReplyWithContext(ctx, req)
	if !success {
		message := strings.TrimSpace(result.ErrorMessage)
		if message == "" {
			message = "Replyer 生成失败"
		}
		code := strings.TrimSpace(result.ErrorCode)
		if code == "" {
			code = "generation_failed"
		}
		return replyerTextResult{}, &replyGenerationError{Code: code, Reason: message, Details: result.ErrorDetails}
	}
	text := strings.TrimSpace(result.Completion.ResponseText)
	if text == "" {
		return replyerTextResult{}, fmt.Errorf("Replyer 返回空回复")
	}
	return replyerTextResult{
		Text:          text,
		MonitorDetail: replyer.BuildReplyMonitorDetail(result),
		PromptHTMLURI: result.PromptHTMLURI,
	}, nil
}

func replyerTarget(target *maisaka.ContextMessage) *replyer.ReplyTarget {
	if target == nil {
		return nil
	}
	parts := replyerMessageParts(*target)
	return &replyer.ReplyTarget{
		MessageID:  target.MessageID,
		SenderName: firstNonEmptyString(target.MetadataString("sender_name"), target.MetadataString("nickname"), target.UserID),
		SenderID:   target.UserID,
		Platform:   target.Platform,
		Content:    replyerRenderedContent(*target, parts),
		IsBotSelf:  target.Role == maisaka.RoleAssistant || target.Source == maisaka.SourceGuidedReply,
		Parts:      parts,
		Images:     replyerMessageImages(*target),
		Quotes:     replyerQuotes(*target),
	}
}

// replyerQuotes 把 Maisaka 元数据里的引用目标投影为 replyer 引用组件
func replyerQuotes(message maisaka.ContextMessage) []replyer.QuoteReference {
	quoteIDs := maisakactx.ExtractQuoteIDs([]maisaka.ContextMessage{message})
	if len(quoteIDs) == 0 {
		return nil
	}
	sender := message.MetadataString("quote_sender")
	content := message.MetadataString("quote_content")
	quotes := make([]replyer.QuoteReference, 0, len(quoteIDs))
	for index, quoteID := range quoteIDs {
		quote := replyer.QuoteReference{MessageID: quoteID}
		if index == 0 {
			quote.Sender = sender
			quote.Content = content
		}
		quotes = append(quotes, quote)
	}
	return quotes
}
