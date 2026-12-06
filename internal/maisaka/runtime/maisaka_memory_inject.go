package runtime

// Maisaka 启发式长期记忆与图片记忆的一次性注入
// 对照 src/maisaka/memory/heuristic_injector.py 与 image_injector.py 的 planner 注入路径

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"MaiGo/internal/A_memorix"
	"MaiGo/internal/common/database"
	maibotcfg "MaiGo/internal/config/maibot"
	"MaiGo/internal/maisaka"
	maisakamemory "MaiGo/internal/maisaka/memory"

	"github.com/bytedance/sonic"
	"go.uber.org/zap"
)

const (
	defaultHeuristicWindowSize     = 20
	defaultHeuristicLimit          = 3
	defaultHeuristicMaxChars       = 1200
	defaultHeuristicMinInterval    = 600
	defaultHeuristicMinNewMessages = 12
)

// buildMaisakaPlannerExtraInjections 构造每轮 Planner 的启发式记忆、人物画像与图片记忆注入
func (a *Agent) buildMaisakaPlannerExtraInjections(session *Session) func(context.Context, *maisaka.ContextMessage, []maisaka.ContextMessage) []string {
	if a == nil || session == nil {
		return nil
	}
	instance := a.instanceConfig()
	var integration maibotcfg.AMemorixIntegrationConfig
	var imageConfig maibotcfg.AMemorixImageMemoryConfig
	if instance != nil {
		integration = instance.Bot.AMemorix.Integration
		imageConfig = instance.Bot.AMemorix.ImageMemory
	}
	var heuristic *maisakamemory.HeuristicMemoryInjector
	if integration.HeuristicMemoryRecallEnabled {
		heuristic = maisakamemory.NewHeuristicMemoryInjector(&agentHeuristicMemoryService{agent: a, session: session})
		heuristic.MinIntervalSeconds = firstPositiveInt(integration.HeuristicMemoryRecallMinIntervalSeconds, defaultHeuristicMinInterval)
		heuristic.MinNewMessages = firstPositiveInt(integration.HeuristicMemoryRecallMinNewMessages, defaultHeuristicMinNewMessages)
		heuristic.MaxReferenceChars = firstPositiveInt(integration.HeuristicMemoryRecallMaxChars, defaultHeuristicMaxChars)
		heuristic.SearchLimit = firstPositiveInt(integration.HeuristicMemoryRecallLimit, defaultHeuristicLimit)
		heuristic.CacheTTLSeconds = integration.HeuristicMemoryRecallCacheTtlSeconds
		heuristic.CrossChatEnabled = integration.HeuristicMemoryCrossChatEnabled
		heuristic.GroupToPrivateEnabled = integration.HeuristicMemoryGroupToPrivateEnabled
		heuristic.PrivateToGroupEnabled = integration.HeuristicMemoryPrivateToGroupEnabled
		heuristic.SessionID = sessionIDForSession(session)
		heuristic.CurrentSessionIsGroup = session.kind == memory.ConversationKindGroup
		heuristic.SessionLookup = func(sessionID string) (bool, bool) {
			record, err := a.chatSessions.GetExistingBySessionID(context.Background(), sessionID)
			if err != nil || record == nil {
				return false, false
			}
			return record.IsGroup(), true
		}
	}
	var imageInjector *maisakamemory.ImageMemoryInjector
	if instance != nil && imageMemoryEnabled(&instance.Bot, &instance.Model) {
		imageInjector = maisakamemory.NewImageMemoryInjector(&agentImageMemoryService{agent: a, session: session}, true)
		imageInjector.CandidateLimit = firstPositiveInt(imageConfig.CandidateLimit, 3)
		imageInjector.SimilarityThreshold = imageConfig.SimilarityThreshold
	}
	// 对齐 Python person_profile.py:229-236：注入开关与上限都读 a_memorix.integration 配置
	profileEnabled := a.memory != nil && session.memory != nil && integration.EnablePersonProfileInjection
	profileMaxProfiles := firstPositiveInt(integration.PersonProfileInjectionMaxProfiles, maisakamemory.PersonProfileMaxProfiles)
	windowSize := firstPositiveInt(integration.HeuristicMemoryRecallWindowSize, defaultHeuristicWindowSize)
	return func(ctx context.Context, trigger *maisaka.ContextMessage, source []maisaka.ContextMessage) []string {
		out := make([]string, 0, 3)
		history := source
		if runtime := session.MaisakaRuntime(); runtime != nil {
			if full := runtime.History(); len(full) > 0 {
				history = full
			}
		}
		if heuristic != nil && len(history) > 0 {
			if rendered := heuristic.BuildInjectionMessage(ctx, sessionIDForSession(session), history); strings.TrimSpace(rendered) != "" {
				out = append(out, rendered)
			}
		}
		if profileEnabled && trigger != nil {
			anchors := make([]maisakamemory.AnchorMessage, 0, len(source))
			for _, message := range source {
				anchors = append(anchors, anchorMessageFromFocus(message, session.kind == memory.ConversationKindGroup))
			}
			service := &focusPersonProfileService{agent: a, ctx: ctx}
			blocks := maisakamemory.BuildPersonProfileInjectionMessages(
				service,
				anchorMessageFromFocus(*trigger, session.kind == memory.ConversationKindGroup),
				anchors,
				profileMaxProfiles,
			)
			for _, block := range blocks {
				if text := strings.TrimSpace(block); text != "" {
					out = append(out, text)
				}
			}
		}
		if imageInjector != nil {
			imageMessages := source
			if len(imageMessages) == 0 {
				imageMessages = history
			}
			sources, messageIDs := maisakaImageSources(imageMessages, windowSize)
			if len(sources) > 0 {
				rendered, err := imageInjector.BuildInjectionMessage(ctx, sessionIDForSession(session), sources, messageIDs)
				if err != nil {
					zap.L().Debug("Maisaka 图片记忆注入失败，已跳过", zap.Error(err))
				} else if strings.TrimSpace(rendered) != "" {
					out = append(out, rendered)
				}
			}
		}
		return out
	}
}

// agentHeuristicMemoryService 把 A_Memorix 检索接到启发式注入器
type agentHeuristicMemoryService struct {
	agent   *Agent
	session *Session
}

// BuildChatImpression 直接从近期消息正文抽取检索印象，避免在 Planner 主链路上同步阻塞等待模型总结
func (s *agentHeuristicMemoryService) BuildChatImpression(_ context.Context, messages []maisaka.ContextMessage) (string, error) {
	instance := s.agent.instanceConfig()
	if instance == nil {
		return "", fmt.Errorf("实例配置未就绪")
	}
	windowSize := firstPositiveInt(instance.Bot.AMemorix.Integration.HeuristicMemoryRecallWindowSize, defaultHeuristicWindowSize)
	recent := messages
	if len(recent) > windowSize {
		recent = recent[len(recent)-windowSize:]
	}
	return heuristicLocalImpression(recent), nil
}

func (s *agentHeuristicMemoryService) SearchRelatedMemory(ctx context.Context, impression string, limit int) ([]maisakamemory.MemoryHit, error) {
	instance := s.agent.instanceConfig()
	if instance == nil {
		return nil, fmt.Errorf("实例配置未就绪")
	}
	integration := instance.Bot.AMemorix.Integration
	crossChat := integration.HeuristicMemoryCrossChatEnabled
	if limit <= 0 {
		limit = firstPositiveInt(integration.HeuristicMemoryRecallLimit, defaultHeuristicLimit)
	}
	requestLimit := limit * 4
	if requestLimit > 20 {
		requestLimit = 20
	}
	request := memorix.SearchRequest{
		Query:         impression,
		Limit:         requestLimit,
		Mode:          "search",
		ChatID:        sessionIDForSession(s.session),
		RespectFilter: true,
	}
	if s.session != nil && s.session.targetID != 0 {
		targetID := strconv.FormatInt(s.session.targetID, 10)
		switch s.session.kind {
		case memory.ConversationKindPrivate:
			request.UserID = targetID
		case memory.ConversationKindGroup:
			request.GroupID = targetID
		}
	}
	if crossChat {
		request.ChatID = ""
		request.RespectFilter = false
	}
	result, err := memorix.DefaultRegistry().Host().Search(ctx, request)
	if err != nil {
		return nil, err
	}
	if !result.Success || result.Filtered {
		return nil, nil
	}
	hits := make([]maisakamemory.MemoryHit, 0, len(result.Hits))
	for _, hit := range result.Hits {
		if strings.TrimSpace(hit.Content) == "" {
			continue
		}
		hits = append(hits, maisakamemory.MemoryHit{
			Content:  hit.Content,
			Type:     hit.HitType,
			Title:    hit.Title,
			Source:   hit.Source,
			Hash:     hit.Hash,
			Metadata: hit.Metadata,
			Score:    hit.Score,
		})
	}
	return hits, nil
}

func (s *agentHeuristicMemoryService) SearchRecentGroupMemory(ctx context.Context, messages []maisaka.ContextMessage, limit int) ([]maisakamemory.MemoryHit, error) {
	instance := s.agent.instanceConfig()
	if instance == nil {
		return nil, fmt.Errorf("实例配置未就绪")
	}
	windowSize := firstPositiveInt(instance.Bot.AMemorix.Integration.HeuristicMemoryRecallWindowSize, defaultHeuristicWindowSize)
	if len(messages) < windowSize || s.session == nil || s.session.kind != memory.ConversationKindGroup {
		return nil, nil
	}
	chatID := sessionIDForSession(s.session)
	if strings.TrimSpace(chatID) == "" {
		return nil, fmt.Errorf("群聊记忆召回缺少真实会话 ID")
	}
	groupID := strconv.FormatInt(s.session.targetID, 10)
	if limit <= 0 {
		limit = firstPositiveInt(instance.Bot.AMemorix.Integration.HeuristicMemoryRecallLimit, defaultHeuristicLimit)
	}
	requestLimit := min(20, limit*4)
	recent := messages[len(messages)-windowSize:]
	recentTexts := make([]string, 0, len(recent))
	for _, message := range recent {
		if text := strings.TrimSpace(message.Content); text != "" {
			recentTexts = append(recentTexts, text)
		}
	}
	if len(recentTexts) == 0 {
		return nil, nil
	}
	result, err := memorix.DefaultRegistry().Host().RetrieveRecentChatContext(ctx, memorix.RecentChatContextRequest{
		Messages:   recentTexts,
		ChatID:     chatID,
		GroupID:    groupID,
		Limit:      requestLimit,
		WindowSize: windowSize,
		CrossChat:  instance.Bot.AMemorix.Integration.HeuristicMemoryCrossChatEnabled,
	})
	if err != nil {
		return nil, err
	}
	if result.Success && result.RetrievalStatus == "unavailable" {
		return nil, nil
	}
	if !result.Success {
		return nil, fmt.Errorf("群聊近期记忆召回失败: %s", result.Error)
	}
	if result.Filtered {
		return nil, nil
	}
	hits := make([]maisakamemory.MemoryHit, 0, len(result.Hits))
	for _, hit := range result.Hits {
		if strings.TrimSpace(hit.Content) == "" {
			continue
		}
		hits = append(hits, maisakamemory.MemoryHit{
			Content: hit.Content, Type: hit.HitType, Title: hit.Title, Source: hit.Source,
			Hash: hit.Hash, Metadata: hit.Metadata, Score: hit.Score,
		})
	}
	return hits, nil
}

func (s *agentHeuristicMemoryService) ResolveHitSources(ctx context.Context, hits []maisakamemory.MemoryHit) map[string]string {
	hashes := make([]string, 0, len(hits))
	for _, hit := range hits {
		hash := strings.TrimSpace(hit.Hash)
		if hash == "" || heuristicHitHasScopeHint(hit) {
			continue
		}
		hashes = append(hashes, hash)
	}
	if len(hashes) == 0 {
		return map[string]string{}
	}
	invoker, ok := memorix.DefaultRegistry().Host().(interface {
		Invoke(ctx context.Context, component string, args map[string]any, timeoutMs *int) (any, error)
	})
	if !ok {
		return map[string]string{}
	}
	payload, err := invoker.Invoke(ctx, "memory_delete_admin", map[string]any{
		"action":   "preview",
		"mode":     "paragraph",
		"selector": map[string]any{"hashes": hashes},
	}, nil)
	if err != nil {
		zap.L().Debug("启发式记忆命中来源解析失败，已按未知来源处理", zap.Error(err))
		return map[string]string{}
	}
	root, ok := payload.(map[string]any)
	if !ok {
		var converted map[string]any
		raw, marshalErr := sonic.Marshal(payload)
		if marshalErr != nil || sonic.Unmarshal(raw, &converted) != nil {
			return map[string]string{}
		}
		root = converted
	}
	if success, _ := root["success"].(bool); !success {
		return map[string]string{}
	}
	sources := make(map[string]string)
	items, _ := root["items"].([]any)
	for _, rawItem := range items {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		if strings.TrimSpace(fmt.Sprint(item["item_type"])) != "paragraph" {
			continue
		}
		hash := strings.TrimSpace(fmt.Sprint(item["item_hash"]))
		source := strings.TrimSpace(fmt.Sprint(item["source"]))
		if hash != "" && source != "" {
			sources[hash] = source
		}
	}
	return sources
}

func heuristicHitHasScopeHint(hit maisakamemory.MemoryHit) bool {
	metadata := hit.Metadata
	if metadata != nil {
		for _, key := range []string{"source", "chat_id", "person_id", "person_ids"} {
			if value, ok := metadata[key]; ok && value != nil && strings.TrimSpace(fmt.Sprint(value)) != "" {
				return true
			}
		}
	}
	source := strings.TrimSpace(hit.Source)
	return strings.HasPrefix(source, maisakamemory.SourceChatSummaryPrefix) || strings.HasPrefix(source, maisakamemory.SourcePersonFactPrefix)
}

// heuristicLocalImpression 从近期真实聊天消息正文拼装检索查询，剥离 Planner XML 前缀
func heuristicLocalImpression(messages []maisaka.ContextMessage) string {
	const maxItems = 6
	collected := make([]string, 0, maxItems)
	for index := len(messages) - 1; index >= 0 && len(collected) < maxItems; index-- {
		message := messages[index]
		if !replyerHistoryMessageAllowed(message) {
			continue
		}
		text := strings.TrimSpace(replyerHistoryContent(message))
		if text == "" {
			continue
		}
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r", " "), "\n", " ")
		if runes := []rune(text); len(runes) > 160 {
			text = strings.TrimRight(string(runes[:160]), " ")
		}
		collected = append(collected, text)
	}
	for left, right := 0, len(collected)-1; left < right; left, right = left+1, right-1 {
		collected[left], collected[right] = collected[right], collected[left]
	}
	return strings.Join(collected, " / ")
}

func firstPositiveInt(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func sessionIDForSession(session *Session) string {
	if session == nil {
		return ""
	}
	if runtime := session.MaisakaRuntime(); runtime != nil {
		return runtime.SessionID()
	}
	return ""
}

func sessionPlatform(session *Session, agent *Agent) string {
	if session == nil || agent == nil {
		return ""
	}
	return agent.conversationPlatform(session.kind, session.targetID)
}

const maxImageMemoryQueries = 3

func maisakaImageSources(messages []maisaka.ContextMessage, windowSize int) ([][]maisakamemory.ContextImageSource, []string) {
	if windowSize <= 0 {
		windowSize = defaultHeuristicWindowSize
	}
	start := len(messages) - windowSize
	if start < 0 {
		start = 0
	}
	for msgIdx := len(messages) - 1; msgIdx >= start; msgIdx-- {
		message := messages[msgIdx]
		if len(message.Images) == 0 {
			continue
		}
		components := make([]maisakamemory.ContextImageSource, 0, min(len(message.Images), maxImageMemoryQueries))
		for index, image := range message.Images {
			hash := imageMediaHash(image.MediaRef)
			if hash == "" {
				continue
			}
			components = append(components, maisakamemory.ContextImageSource{
				BinaryHash:    hash,
				ComponentPath: strconv.Itoa(index),
			})
			if len(components) >= maxImageMemoryQueries {
				break
			}
		}
		if len(components) > 0 {
			return [][]maisakamemory.ContextImageSource{components}, []string{message.MessageID}
		}
	}
	return nil, nil
}

// deferredMediaSHA256 从 deferred-media:<dir>/<64-hex-sha256> 直接提取文件名中的 SHA-256，避免读盘
func deferredMediaSHA256(mediaRef string) (string, bool) {
	if !strings.HasPrefix(mediaRef, maisaka.DeferredMediaMarkerPrefix) {
		return "", false
	}
	path := strings.TrimPrefix(mediaRef, maisaka.DeferredMediaMarkerPrefix)
	base := filepath.Base(path)
	if len(base) != 64 {
		return "", false
	}
	for i := 0; i < len(base); i++ {
		c := base[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", false
		}
	}
	return strings.ToLower(base), true
}

// imageMediaHash 对 base64、文件或引用计算内容哈希
func imageMediaHash(mediaRef string) string {
	raw := strings.TrimSpace(mediaRef)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, maisaka.DeferredMediaMarkerPrefix) {
		if hash, ok := deferredMediaSHA256(raw); ok {
			return hash
		}
		path := strings.TrimPrefix(raw, maisaka.DeferredMediaMarkerPrefix)
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return imageSHA256(data)
		}
		if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
			return imageSHA256([]byte(path))
		}
		return ""
	}
	if strings.HasPrefix(raw, "base64://") {
		raw = strings.TrimPrefix(raw, "base64://")
	}
	if decoded, err := base64.StdEncoding.DecodeString(raw); err == nil && len(decoded) > 0 {
		return imageSHA256(decoded)
	}
	if bytes, err := os.ReadFile(raw); err == nil && len(bytes) > 0 {
		return imageSHA256(bytes)
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return imageSHA256([]byte(raw))
	}
	return ""
}

// agentImageMemoryService 用 A_Memorix image_memory component 查询同图与相似图
type agentImageMemoryService struct {
	agent   *Agent
	session *Session
}

func (s *agentImageMemoryService) SearchImageMemory(ctx context.Context, contentHash, externalRef, sessionID string, candidateLimit int, similarityThreshold float64) (maisakamemory.ImageMemorySearchResult, error) {
	if strings.TrimSpace(contentHash) == "" {
		return maisakamemory.ImageMemorySearchResult{Success: true}, nil
	}
	host := memorix.DefaultRegistry().Host()
	invoker, ok := host.(imageMemoryInvoker)
	if !ok {
		return maisakamemory.ImageMemorySearchResult{Success: false, Error: "A_Memorix 图片记忆服务未接线"}, nil
	}
	limit := candidateLimit
	if limit <= 0 {
		limit = 3
	}
	payload := map[string]any{
		"action":               "search",
		"content_hash":         contentHash,
		"current_external_ref": externalRef,
		"chat_id":              sessionID,
		"session_id":           sessionID,
		"candidate_limit":      limit,
	}
	if similarityThreshold > 0 {
		payload["similarity_threshold"] = similarityThreshold
	}
	result, err := invoker.Invoke(ctx, "image_memory", payload, nil)
	if err != nil {
		return maisakamemory.ImageMemorySearchResult{Success: false, Error: err.Error()}, nil
	}
	mapped, ok := result.(map[string]any)
	if !ok {
		return maisakamemory.ImageMemorySearchResult{Success: false, Error: "图片记忆返回非对象"}, nil
	}
	success := true
	if value, exists := mapped["success"].(bool); exists {
		success = value
	}
	searchResult := maisakamemory.ImageMemorySearchResult{
		Success: success,
		Error:   mapStringValue(mapped, "error"),
	}
	for _, hit := range mapList(mapped["hits"]) {
		item := maisakamemory.ImageMemoryHit{
			MatchKind:  mapStringValue(hit, "match_kind"),
			Similarity: mapNumberValue(hit, "similarity"),
		}
		for _, observation := range mapList(hit["observations"]) {
			if text := imageObservationText(observation); text != "" {
				item.Observations = append(item.Observations, text)
			}
		}
		for _, memory := range mapList(hit["related_memories"]) {
			content := imageObservationText(memory)
			if content == "" {
				continue
			}
			item.RelatedMemories = append(item.RelatedMemories, maisakamemory.ImageRelatedMemory{
				Content:    content,
				TargetType: mapStringValue(memory, "target_type"),
				TargetID:   mapStringValue(memory, "target_id"),
			})
		}
		searchResult.Hits = append(searchResult.Hits, item)
	}
	return searchResult, nil
}

// mapList 兼容 Go 运行时直接返回的 []map 与 JSON 解码后的 []any
func mapList(value any) []map[string]any {
	switch items := value.(type) {
	case []map[string]any:
		return items
	case []any:
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if mapped, ok := item.(map[string]any); ok {
				out = append(out, mapped)
			}
		}
		return out
	}
	return nil
}

func mapStringValue(mapped map[string]any, key string) string {
	if mapped == nil {
		return ""
	}
	value, _ := mapped[key].(string)
	return strings.TrimSpace(value)
}

func mapNumberValue(mapped map[string]any, key string) float64 {
	if mapped == nil {
		return 0
	}
	switch value := mapped[key].(type) {
	case float64:
		return value
	case float32:
		return float64(value)
	case int:
		return float64(value)
	case int64:
		return float64(value)
	}
	return 0
}

func imageObservationText(mapped map[string]any) string {
	if mapped == nil {
		return ""
	}
	return firstNonEmptyString(mapStringValue(mapped, "content"), mapStringValue(mapped, "text"), mapStringValue(mapped, "summary"))
}

// imageSHA256 计算图片内容摘要，供 A_Memorix 同图检索
func imageSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
