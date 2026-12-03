package webuiapi

// 记忆修正预览的 chat_id 解析，对齐 memory.py _resolve_memory_correction_chat_id

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"gorm.io/gorm"

	"MaiGo/internal/chat/session"
	"MaiGo/internal/webui/routers/chat"
)

func normalizeMemoryCorrectionChatLookup(value any) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(anyTrimmed(value)))), "")
}

func compactMemoryCorrectionChatTokens(parts []any) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(anyTrimmed(part))
		if token == "" {
			continue
		}
		if _, exists := seen[token]; exists {
			continue
		}
		seen[token] = struct{}{}
		out = append(out, token)
	}
	return out
}

func memoryCorrectionChatLookupTokens(rec *chatsession.Record, latest *chat.LatestChatMessage) []string {
	if rec == nil {
		return nil
	}
	sessionID := strings.TrimSpace(rec.SessionID)
	groupID := ""
	if rec.GroupID != nil {
		groupID = strings.TrimSpace(*rec.GroupID)
	}
	userID := ""
	if rec.UserID != nil {
		userID = strings.TrimSpace(*rec.UserID)
	}
	groupName := ""
	if rec.GroupName != nil {
		groupName = strings.TrimSpace(*rec.GroupName)
	}
	privateName := ""
	switch {
	case rec.UserCardname != nil && strings.TrimSpace(*rec.UserCardname) != "":
		privateName = strings.TrimSpace(*rec.UserCardname)
	case rec.UserNickname != nil && strings.TrimSpace(*rec.UserNickname) != "":
		privateName = strings.TrimSpace(*rec.UserNickname)
	case latest != nil && strings.TrimSpace(latest.Nickname) != "":
		privateName = strings.TrimSpace(latest.Nickname)
	}
	chatName := chat.ChatDisplayName(rec, latest)
	parts := []any{
		sessionID,
		chatName,
		rec.Platform,
		rec.AccountID,
		rec.Scope,
		groupID,
		groupName,
	}
	if groupID != "" {
		parts = append(parts, "群聊"+groupID)
	}
	parts = append(parts, userID, privateName)
	if userID != "" {
		parts = append(parts, "用户"+userID)
	}
	if privateName != "" {
		parts = append(parts, privateName+"的私聊")
	}
	return compactMemoryCorrectionChatTokens(parts)
}

func scoreMemoryCorrectionChatLookup(queryToken string, tokens []string) int {
	normalized := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if n := normalizeMemoryCorrectionChatLookup(token); n != "" {
			normalized = append(normalized, n)
		}
	}
	if queryToken == "" || len(normalized) == 0 {
		return 0
	}
	for _, token := range normalized {
		if queryToken == token {
			return 100
		}
	}
	for _, token := range normalized {
		if strings.HasPrefix(token, queryToken) {
			return 85
		}
	}
	for _, token := range normalized {
		if len(token) >= 4 && strings.HasPrefix(queryToken, token) {
			return 75
		}
	}
	for _, token := range normalized {
		if strings.Contains(token, queryToken) {
			return 65
		}
	}
	for _, token := range normalized {
		if len(token) >= 4 && strings.Contains(queryToken, token) {
			return 55
		}
	}
	return 0
}

func formatMemoryCorrectionChatLookupLabel(rec *chatsession.Record, latest *chat.LatestChatMessage) string {
	sessionID := strings.TrimSpace(rec.SessionID)
	chatName := chat.ChatDisplayName(rec, latest)
	groupID := ""
	if rec.GroupID != nil {
		groupID = strings.TrimSpace(*rec.GroupID)
	}
	userID := ""
	if rec.UserID != nil {
		userID = strings.TrimSpace(*rec.UserID)
	}
	identifier := groupID
	if identifier == "" {
		identifier = userID
	}
	if identifier == "" {
		identifier = sessionID
	}
	if identifier != "" && identifier != chatName {
		return chatName + "(" + identifier + ")"
	}
	return chatName
}

// resolveMemoryCorrectionChatID 将 WebUI 填写的聊天流名称/标识解析为 session_id
func (d Deps) resolveMemoryCorrectionChatID(ctx context.Context, chatID string) (string, error) {
	raw := strings.TrimSpace(chatID)
	if raw == "" {
		return "", nil
	}
	db := d.chatDeps().ChatDB()
	if db == nil {
		return raw, nil
	}
	manager := chatsession.NewManager(db)
	if rec, err := manager.GetExistingBySessionID(ctx, raw); err == nil && rec != nil {
		return strings.TrimSpace(rec.SessionID), nil
	}
	queryToken := normalizeMemoryCorrectionChatLookup(raw)
	if queryToken == "" {
		return raw, nil
	}
	var records []chatsession.Record
	err := db.WithContext(ctx).Model(&chatsession.Record{}).
		Order("CASE WHEN last_active_timestamp IS NULL THEN 1 ELSE 0 END").
		Order("last_active_timestamp DESC").
		Order("created_timestamp DESC").
		Find(&records).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return raw, nil
		}
		return "", fmt.Errorf("查询聊天流失败: %w", err)
	}
	type scored struct {
		score int
		rec   *chatsession.Record
	}
	scoredRows := make([]scored, 0)
	for index := range records {
		rec := &records[index]
		sessionID := strings.TrimSpace(rec.SessionID)
		if sessionID == "" {
			continue
		}
		var latest *chat.LatestChatMessage
		if (rec.IsGroup() && (rec.GroupName == nil || strings.TrimSpace(*rec.GroupName) == "")) ||
			(!rec.IsGroup() && rec.UserNickname == nil && rec.UserCardname == nil) {
			latest = d.chatDeps().LatestChatMessage(ctx, sessionID)
		}
		tokens := memoryCorrectionChatLookupTokens(rec, latest)
		score := scoreMemoryCorrectionChatLookup(queryToken, tokens)
		if score > 0 {
			scoredRows = append(scoredRows, scored{score: score, rec: rec})
		}
	}
	if len(scoredRows) == 0 {
		return raw, nil
	}
	sort.SliceStable(scoredRows, func(i, j int) bool {
		return scoredRows[i].score > scoredRows[j].score
	})
	bestScore := scoredRows[0].score
	best := make([]*chatsession.Record, 0)
	for _, row := range scoredRows {
		if row.score == bestScore {
			best = append(best, row.rec)
		}
	}
	if len(best) > 1 {
		labels := make([]string, 0, 5)
		for index, rec := range best {
			if index >= 5 {
				break
			}
			var latest *chat.LatestChatMessage
			if (rec.IsGroup() && (rec.GroupName == nil || strings.TrimSpace(*rec.GroupName) == "")) ||
				(!rec.IsGroup() && rec.UserNickname == nil && rec.UserCardname == nil) {
				latest = d.chatDeps().LatestChatMessage(ctx, strings.TrimSpace(rec.SessionID))
			}
			labels = append(labels, formatMemoryCorrectionChatLookupLabel(rec, latest))
		}
		return "", &memoryCorrectionChatAmbiguousError{raw: raw, candidates: strings.Join(labels, "、")}
	}
	return strings.TrimSpace(best[0].SessionID), nil
}

type memoryCorrectionChatAmbiguousError struct {
	raw        string
	candidates string
}

func (e *memoryCorrectionChatAmbiguousError) Error() string {
	return fmt.Sprintf(
		"聊天流匹配不唯一: %s，请填写更完整的名称、群号、用户 ID 或 session_id。候选：%s",
		e.raw, e.candidates,
	)
}

func writeMemoryCorrectionChatResolveError(w http.ResponseWriter, err error) {
	if amb, ok := err.(*memoryCorrectionChatAmbiguousError); ok {
		writeAPIError(w, http.StatusBadRequest, amb.Error())
		return
	}
	writeAPIError(w, http.StatusInternalServerError, err.Error())
}
