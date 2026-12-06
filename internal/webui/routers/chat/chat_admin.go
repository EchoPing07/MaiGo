package chat

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"

	"MaiGo/internal/chat/session"
	"MaiGo/internal/common/database"
	"MaiGo/internal/learners"
	"MaiGo/internal/person_info"
)

const chatSQLInChunkSize = 500

type LatestChatMessage struct {
	Nickname string
	UserID   int64
	GroupID  *string
	Time     time.Time
}

// chatSessionListRow 是列表/详情共用的聊天流序列化结果
type chatSessionListRow struct {
	ID              uint
	SessionID       string
	DisplayName     string
	ChatType        string
	TargetID        string
	ExternalTarget  string
	Platform        string
	AccountID       *string
	Scope           *string
	UserID          *string
	UserNickname    *string
	UserCardname    *string
	GroupID         *string
	GroupName       *string
	MessageCount    int
	ExpressionCount int
	JargonCount     int
	CreatedAt       float64
	LastActiveAt    *float64
	LatestMessageAt *float64
}

func (d Deps) ChatDB() *gorm.DB {
	if d.Memory == nil {
		return nil
	}
	return d.Memory.GetDB()
}

func chatTargetID(rec *chatsession.Record) string {
	return rec.TargetID()
}

func chatTypeOf(rec *chatsession.Record) string {
	if rec.IsGroup() {
		return "group"
	}
	return "private"
}

func chatTimestampPtr(value *time.Time) *float64 {
	if value == nil || value.IsZero() {
		return nil
	}
	seconds := float64(value.UnixNano()) / 1e9
	return &seconds
}

func ChatDisplayName(rec *chatsession.Record, latest *LatestChatMessage) string {
	if rec.IsGroup() {
		if rec.GroupName != nil && strings.TrimSpace(*rec.GroupName) != "" {
			return strings.TrimSpace(*rec.GroupName)
		}
		return "群聊" + chatTargetID(rec)
	}
	if rec.UserCardname != nil && strings.TrimSpace(*rec.UserCardname) != "" {
		return strings.TrimSpace(*rec.UserCardname) + "的私聊"
	}
	if rec.UserNickname != nil && strings.TrimSpace(*rec.UserNickname) != "" {
		return strings.TrimSpace(*rec.UserNickname) + "的私聊"
	}
	if latest != nil && strings.TrimSpace(latest.Nickname) != "" {
		return strings.TrimSpace(latest.Nickname) + "的私聊"
	}
	if userID := chatTargetID(rec); userID != "" {
		return "用户" + userID + "的私聊"
	}
	return rec.SessionID
}

func (d Deps) LatestChatMessage(ctx context.Context, sessionID string) *LatestChatMessage {
	db := d.ChatDB()
	if db == nil || sessionID == "" {
		return nil
	}
	var row memory.MessageLog
	if err := db.WithContext(ctx).Where("session_id = ?", sessionID).Order("timestamp DESC").Limit(1).Find(&row).Error; err != nil {
		return nil
	}
	if row.ID == 0 {
		return nil
	}
	return &LatestChatMessage{Nickname: row.UserNickname, UserID: row.UserID, Time: row.Timestamp}
}

func uniqueNonEmptyStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

func chatSessionNeedsLatestMessage(rec *chatsession.Record) bool {
	if rec == nil || rec.SessionID == "" {
		return false
	}
	if rec.IsGroup() {
		return rec.GroupName == nil || strings.TrimSpace(*rec.GroupName) == ""
	}
	return rec.UserNickname == nil && rec.UserCardname == nil
}

func (d Deps) latestChatMessages(ctx context.Context, sessionIDs []string) map[string]*LatestChatMessage {
	result := map[string]*LatestChatMessage{}
	db := d.ChatDB()
	uniqueIDs := uniqueNonEmptyStrings(sessionIDs)
	if db == nil || len(uniqueIDs) == 0 {
		return result
	}
	for start := 0; start < len(uniqueIDs); start += chatSQLInChunkSize {
		end := start + chatSQLInChunkSize
		if end > len(uniqueIDs) {
			end = len(uniqueIDs)
		}
		chunk := uniqueIDs[start:end]
		var rows []memory.MessageLog
		if err := db.WithContext(ctx).
			Select("session_id, user_nickname, user_id, timestamp").
			Where("id IN (SELECT MAX(id) FROM mai_messages WHERE session_id IN ? GROUP BY session_id)", chunk).
			Find(&rows).Error; err != nil {
			continue
		}
		for _, row := range rows {
			if row.SessionID == "" {
				continue
			}
			result[row.SessionID] = &LatestChatMessage{
				Nickname: row.UserNickname,
				UserID:   row.UserID,
				Time:     row.Timestamp,
			}
		}
	}
	return result
}

func (d Deps) chatSessionCounts(ctx context.Context, sessionIDs []string) (map[string]int, map[string]int, map[string]int, error) {
	messages := map[string]int{}
	expressions := map[string]int{}
	jargons := map[string]int{}
	db := d.ChatDB()
	uniqueIDs := uniqueNonEmptyStrings(sessionIDs)
	if db == nil || len(uniqueIDs) == 0 {
		return messages, expressions, jargons, nil
	}
	for _, id := range uniqueIDs {
		jargons[id] = 0
	}
	type countRow struct {
		SessionID string
		Count     int
	}
	for start := 0; start < len(uniqueIDs); start += chatSQLInChunkSize {
		end := start + chatSQLInChunkSize
		if end > len(uniqueIDs) {
			end = len(uniqueIDs)
		}
		chunk := uniqueIDs[start:end]
		var messageRows []countRow
		if err := db.WithContext(ctx).Model(&memory.MessageLog{}).
			Select("session_id, count(*) AS count").Where("session_id IN ?", chunk).
			Group("session_id").Scan(&messageRows).Error; err != nil {
			return nil, nil, nil, err
		}
		for _, row := range messageRows {
			messages[row.SessionID] = row.Count
		}
		var expressionRows []countRow
		if err := db.WithContext(ctx).Model(&learners.Expression{}).
			Select("session_id, count(*) AS count").Where("session_id IN ?", chunk).
			Group("session_id").Scan(&expressionRows).Error; err == nil {
			for _, row := range expressionRows {
				expressions[row.SessionID] = row.Count
			}
		}
		var jargonRows []countRow
		if err := db.WithContext(ctx).Raw(
			"SELECT je.key AS session_id, COUNT(DISTINCT jargons.id) AS count FROM jargons, json_each(jargons.session_id_dict) je WHERE jargons.session_id_dict IS NOT NULL AND jargons.session_id_dict <> '' AND json_valid(jargons.session_id_dict) AND json_type(jargons.session_id_dict) = 'object' AND je.key IN ? GROUP BY je.key",
			chunk,
		).Scan(&jargonRows).Error; err == nil {
			for _, row := range jargonRows {
				jargons[row.SessionID] = row.Count
			}
		}
	}
	return messages, expressions, jargons, nil
}

func buildChatSessionRowWithLatest(rec *chatsession.Record, latest *LatestChatMessage, messageCount, expressionCount, jargonCount int) chatSessionListRow {
	targetID := chatTargetID(rec)
	// external_target 是平台侧原始目标标识；QQ 为群号/QQ，非 QQ 为原始字符串
	externalTarget := targetID
	row := chatSessionListRow{
		ID:              rec.ID,
		SessionID:       rec.SessionID,
		DisplayName:     ChatDisplayName(rec, latest),
		ChatType:        chatTypeOf(rec),
		TargetID:        targetID,
		ExternalTarget:  externalTarget,
		Platform:        rec.Platform,
		AccountID:       rec.AccountID,
		Scope:           rec.Scope,
		UserID:          rec.UserID,
		UserNickname:    rec.UserNickname,
		UserCardname:    rec.UserCardname,
		GroupID:         rec.GroupID,
		GroupName:       rec.GroupName,
		MessageCount:    messageCount,
		ExpressionCount: expressionCount,
		JargonCount:     jargonCount,
		CreatedAt:       float64(rec.CreatedTimestamp.UnixNano()) / 1e9,
		LastActiveAt:    chatTimestampPtr(rec.LastActiveTimestamp),
	}
	if latest != nil {
		row.LatestMessageAt = chatTimestampPtr(&latest.Time)
	}
	return row
}

func (d Deps) buildChatSessionRow(ctx context.Context, rec *chatsession.Record, messageCount, expressionCount, jargonCount int) chatSessionListRow {
	var latest *LatestChatMessage
	if chatSessionNeedsLatestMessage(rec) {
		latest = d.LatestChatMessage(ctx, rec.SessionID)
	}
	return buildChatSessionRowWithLatest(rec, latest, messageCount, expressionCount, jargonCount)
}

func (row chatSessionListRow) response() map[string]any {
	return map[string]any{
		"id":                row.ID,
		"session_id":        row.SessionID,
		"display_name":      row.DisplayName,
		"chat_type":         row.ChatType,
		"target_id":         row.TargetID,
		"external_target":   row.ExternalTarget,
		"platform":          row.Platform,
		"account_id":        row.AccountID,
		"scope":             row.Scope,
		"user_id":           row.UserID,
		"user_nickname":     row.UserNickname,
		"user_cardname":     row.UserCardname,
		"group_id":          row.GroupID,
		"group_name":        row.GroupName,
		"message_count":     row.MessageCount,
		"expression_count":  row.ExpressionCount,
		"jargon_count":      row.JargonCount,
		"created_at":        row.CreatedAt,
		"last_active_at":    row.LastActiveAt,
		"latest_message":    "",
		"latest_message_at": row.LatestMessageAt,
	}
}

func (d Deps) listChatSessionRows(ctx context.Context, limit, offset int) ([]chatSessionListRow, int64, error) {
	db := d.ChatDB()
	if db == nil {
		return nil, 0, gorm.ErrInvalidDB
	}
	var total int64
	if err := db.WithContext(ctx).Model(&chatsession.Record{}).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var records []chatsession.Record
	if err := db.WithContext(ctx).Model(&chatsession.Record{}).
		Order("CASE WHEN last_active_timestamp IS NULL THEN 1 ELSE 0 END").
		Order("last_active_timestamp DESC").Order("created_timestamp DESC").Order("id DESC").
		Offset(offset).Limit(limit).Find(&records).Error; err != nil {
		return nil, 0, err
	}
	ids := make([]string, 0, len(records))
	needLatestIDs := make([]string, 0, len(records))
	for index := range records {
		rec := &records[index]
		if rec.SessionID != "" {
			ids = append(ids, rec.SessionID)
			if chatSessionNeedsLatestMessage(rec) {
				needLatestIDs = append(needLatestIDs, rec.SessionID)
			}
		}
	}
	messages, expressions, jargons, err := d.chatSessionCounts(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	latestBySession := d.latestChatMessages(ctx, needLatestIDs)
	rows := make([]chatSessionListRow, 0, len(records))
	for index := range records {
		rec := &records[index]
		rows = append(rows, buildChatSessionRowWithLatest(rec, latestBySession[rec.SessionID], messages[rec.SessionID], expressions[rec.SessionID], jargons[rec.SessionID]))
	}
	return rows, total, nil
}

func (d Deps) findChatSession(ctx context.Context, sessionID string) (*chatsession.Record, error) {
	db := d.ChatDB()
	if db == nil {
		return nil, gorm.ErrInvalidDB
	}
	var record chatsession.Record
	if err := db.WithContext(ctx).Where("session_id = ?", sessionID).Limit(1).Find(&record).Error; err != nil {
		return nil, err
	}
	if record.ID == 0 {
		return nil, nil
	}
	return &record, nil
}

func (d Deps) resolveChatTargetRecords(ctx context.Context, platform, targetID, ruleType string) ([]chatsession.Record, error) {
	manager := chatsession.NewManager(d.Memory.GetDB())
	return manager.ResolveSessionsByTarget(ctx, platform, targetID, ruleType)
}

func (d Deps) chatPlatformCounts(ctx context.Context) ([]map[string]any, error) {
	db := d.ChatDB()
	if db == nil {
		return nil, gorm.ErrInvalidDB
	}
	type platformRow struct {
		Platform string
		Count    int
	}
	var rows []platformRow
	if err := db.WithContext(ctx).Model(&personinfo.PersonInfo{}).
		Select("platform, count(*) AS count").Group("platform").Order("count DESC").Scan(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.Platform) == "" {
			continue
		}
		result = append(result, map[string]any{"platform": row.Platform, "count": row.Count})
	}
	return result, nil
}
