package stats

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// sqliteDetailedProvider 使用 SQLite 兼容 SQL 读取 MaiBot 业务表
type sqliteDetailedProvider struct {
	db *gorm.DB
}

// NewSQLiteDetailedProvider 创建 SQLite 详细统计查询器
func NewSQLiteDetailedProvider(db *gorm.DB) DetailedProvider {
	return &sqliteDetailedProvider{db: db}
}

func sqliteBoundTime(value time.Time) string {
	return value.In(time.Local).Format("2006-01-02 15:04:05")
}

func sqliteTimeCompare(column string) string {
	// modernc 把时间写成 "2026-11-05 10:30:00 +0800 CST"，截取墙钟前缀后按文本比较
	return "replace(substr(COALESCE(" + column + ", ''), 1, 19), 'T', ' ')"
}

func parseSQLiteDetailedTime(raw string) (time.Time, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return time.Time{}, fmt.Errorf("SQLite 时间字段为空")
	}
	if parsed, ok := parseSQLiteDetailedTimeFast(value); ok {
		return parsed, nil
	}
	layouts := [...]string{
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02T15:04:05.999999999-07:00",
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析 SQLite 时间 %q", raw)
}

func parseSQLiteDetailedTimeFast(s string) (time.Time, bool) {
	if len(s) < 19 {
		return time.Time{}, false
	}
	if s[4] != '-' || s[7] != '-' || (s[10] != ' ' && s[10] != 'T') || s[13] != ':' || s[16] != ':' {
		return time.Time{}, false
	}
	year, ok1 := parseDigits(s[0:4])
	month, ok2 := parseDigits(s[5:7])
	day, ok3 := parseDigits(s[8:10])
	hour, ok4 := parseDigits(s[11:13])
	minute, ok5 := parseDigits(s[14:16])
	second, ok6 := parseDigits(s[17:19])
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return time.Time{}, false
	}
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	pos := 19
	nsec := 0
	if pos < len(s) && s[pos] == '.' {
		pos++
		fracStart := pos
		scale := 100000000
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			if scale > 0 {
				nsec += int(s[pos]-'0') * scale
				scale /= 10
			}
			pos++
		}
		if pos == fracStart || pos-fracStart > 9 {
			return time.Time{}, false
		}
	}
	rest := s[pos:]
	if rest == "" {
		return time.Date(year, time.Month(month), day, hour, minute, second, nsec, time.Local), true
	}
	if rest == "Z" {
		return time.Date(year, time.Month(month), day, hour, minute, second, nsec, time.UTC), true
	}
	if len(rest) == 6 && (rest[0] == '+' || rest[0] == '-') && rest[3] == ':' {
		offH, okH := parseDigits(rest[1:3])
		offM, okM := parseDigits(rest[4:6])
		if !okH || !okM || offH > 23 || offM > 59 {
			return time.Time{}, false
		}
		offset := (offH*60 + offM) * 60
		if rest[0] == '-' {
			offset = -offset
		}
		loc := time.FixedZone("", offset)
		t := time.Date(year, time.Month(month), day, hour, minute, second, nsec, loc)
		if _, localOffset := t.In(time.Local).Zone(); localOffset == offset {
			return time.Date(year, time.Month(month), day, hour, minute, second, nsec, time.Local), true
		}
		return t, true
	}
	return time.Time{}, false
}

func parseDigits(s string) (int, bool) {
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, len(s) > 0
}

func (p *sqliteDetailedProvider) EarliestStatisticsTime(ctx context.Context) (time.Time, bool, error) {
	if p == nil || p.db == nil {
		return time.Time{}, false, nil
	}
	queries := []struct {
		table string
		query string
	}{
		{"llm_usage", "SELECT MIN(timestamp) FROM llm_usage"},
		{"mai_messages", "SELECT MIN(COALESCE(received_at, timestamp)) FROM mai_messages"},
		{"online_time", "SELECT MIN(start_timestamp) FROM online_time"},
		{"tool_records", "SELECT MIN(timestamp) FROM tool_records"},
	}
	var earliest time.Time
	found := false
	for _, item := range queries {
		if !p.db.Migrator().HasTable(item.table) {
			continue
		}
		var raw sql.NullString
		if err := p.db.WithContext(ctx).Raw(item.query).Scan(&raw).Error; err != nil {
			return time.Time{}, false, fmt.Errorf("查询 %s 最早时间失败: %w", item.table, err)
		}
		if !raw.Valid || strings.TrimSpace(raw.String) == "" {
			continue
		}
		parsed, err := parseSQLiteDetailedTime(raw.String)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("解析 %s 最早时间失败: %w", item.table, err)
		}
		if !found || parsed.Before(earliest) {
			earliest = parsed
			found = true
		}
	}
	return earliest, found, nil
}

func (p *sqliteDetailedProvider) UsageSince(ctx context.Context, start time.Time) ([]DetailedUsage, error) {
	if p == nil || p.db == nil {
		return nil, nil
	}
	query := `SELECT id, ` + sqliteTimestampExpression("timestamp") + ` AS timestamp,
		COALESCE(request_type, ''), COALESCE(model_api_provider_name, ''), COALESCE(model_assign_name, ''),
		COALESCE(model_name, ''), COALESCE(session_id, ''), COALESCE(task_name, ''),
		COALESCE(prompt_tokens, 0), COALESCE(completion_tokens, 0), COALESCE(prompt_cache_enabled, 0),
		COALESCE(prompt_cache_hit_tokens, 0), COALESCE(prompt_cache_miss_tokens, 0), COALESCE(cost, 0), COALESCE(time_cost, 0)
		FROM llm_usage
		WHERE ` + sqliteTimeCompare("timestamp") + ` >= ?
		ORDER BY id`
	rows, err := p.db.WithContext(ctx).Raw(query, sqliteBoundTime(start)).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DetailedUsage, 0, 256)
	intern := make(map[string]string, 64)
	internStr := func(s string) string {
		if s == "" {
			return ""
		}
		if existing, ok := intern[s]; ok {
			return existing
		}
		intern[s] = s
		return s
	}
	var row DetailedUsage
	var timestamp string
	for rows.Next() {
		if err := rows.Scan(&row.ID, &timestamp, &row.RequestType, &row.ProviderName, &row.ModelAssignName,
			&row.ModelName, &row.SessionID, &row.TaskName, &row.PromptTokens, &row.CompletionTokens,
			&row.PromptCacheEnabled, &row.PromptCacheHitTokens, &row.PromptCacheMissTokens, &row.Cost, &row.TimeCost); err != nil {
			return nil, err
		}
		row.Timestamp, err = parseSQLiteDetailedTime(timestamp)
		if err != nil {
			return nil, err
		}
		row.RequestType = internStr(row.RequestType)
		row.ProviderName = internStr(row.ProviderName)
		row.ModelAssignName = internStr(row.ModelAssignName)
		row.ModelName = internStr(row.ModelName)
		row.SessionID = internStr(row.SessionID)
		row.TaskName = internStr(row.TaskName)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *sqliteDetailedProvider) UsageHourlyBetween(ctx context.Context, startBucket, endBucket time.Time) ([]UsageEntry, error) {
	if p == nil || p.db == nil {
		return nil, nil
	}
	return UsageHourlyRows(ctx, p.db, startBucket, endBucket)
}

func (p *sqliteDetailedProvider) MessageChatsSince(ctx context.Context, start time.Time) ([]DetailedMessageChat, error) {
	if p == nil || p.db == nil {
		return nil, nil
	}
	query := `WITH scoped AS (
		SELECT ml.id,
			CASE WHEN ml.conversation_kind = 'group' THEN 'g' || CAST(ml.target_id AS TEXT) ELSE 'u' || CAST(ml.target_id AS TEXT) END AS chat_id,
			CASE WHEN ml.conversation_kind = 'group'
				THEN COALESCE(NULLIF(ct.name, ''), '群' || CAST(ml.target_id AS TEXT))
				ELSE COALESCE(NULLIF(ml.user_nickname, ''), NULLIF(ct.name, ''), '用户' || CAST(ml.target_id AS TEXT))
			END AS chat_name,
			COALESCE(ml.received_at, ml.timestamp) AS statistics_time
		FROM mai_messages ml
		LEFT JOIN conversation_targets ct
			ON ct.conversation_kind = ml.conversation_kind AND ct.target_id = ml.target_id
		WHERE (` + sqliteTimeCompare("ml.received_at") + ` >= ?
			OR ` + sqliteTimeCompare("ml.timestamp") + ` >= ?)
	), aggregated AS (
		SELECT chat_id, COUNT(*) AS message_count, MAX(statistics_time) AS latest_timestamp
		FROM scoped GROUP BY chat_id
	)
	SELECT a.chat_id,
		(SELECT s2.chat_name FROM scoped s2 WHERE s2.chat_id = a.chat_id
			ORDER BY s2.statistics_time DESC, s2.id DESC LIMIT 1) AS chat_name,
		a.message_count, ` + sqliteTimestampExpression("a.latest_timestamp") + ` AS latest_timestamp
	FROM aggregated a ORDER BY a.chat_id`
	var rows []struct {
		ChatID          string
		ChatName        string
		MessageCount    int64
		LatestTimestamp string
	}
	bound := sqliteBoundTime(start)
	if err := p.db.WithContext(ctx).Raw(query, bound, bound).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]DetailedMessageChat, 0, len(rows))
	for _, row := range rows {
		latest, err := parseSQLiteDetailedTime(row.LatestTimestamp)
		if err != nil {
			return nil, err
		}
		out = append(out, DetailedMessageChat{ChatID: row.ChatID, ChatName: row.ChatName, MessageCount: row.MessageCount, LatestTimestamp: latest})
	}
	return out, nil
}

func (p *sqliteDetailedProvider) ReplyCountSince(ctx context.Context, start time.Time, toolName string) (int64, error) {
	if p == nil || p.db == nil || !p.db.Migrator().HasTable("tool_records") {
		return 0, nil
	}
	var count int64
	if err := p.db.WithContext(ctx).Raw(
		"SELECT COUNT(*) FROM tool_records WHERE "+sqliteTimeCompare("timestamp")+" >= ? AND tool_name = ?",
		sqliteBoundTime(start), toolName).Scan(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func (p *sqliteDetailedProvider) OnlineIntervalsSince(ctx context.Context, start time.Time) ([]OnlineInterval, error) {
	if p == nil || p.db == nil || !p.db.Migrator().HasTable("online_time") {
		return nil, nil
	}
	var rows []struct {
		StartTimestamp string
		EndTimestamp   string
	}
	if err := p.db.WithContext(ctx).Raw(
		"SELECT "+sqliteTimestampExpression("start_timestamp")+" AS start_timestamp, "+
			sqliteTimestampExpression("end_timestamp")+" AS end_timestamp FROM online_time WHERE "+
			sqliteTimeCompare("end_timestamp")+" >= ? ORDER BY start_timestamp",
		sqliteBoundTime(start)).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]OnlineInterval, 0, len(rows))
	for _, row := range rows {
		startTime, err := parseSQLiteDetailedTime(row.StartTimestamp)
		if err != nil {
			return nil, err
		}
		endTime, err := parseSQLiteDetailedTime(row.EndTimestamp)
		if err != nil {
			return nil, err
		}
		out = append(out, OnlineInterval{Start: startTime, End: endTime})
	}
	return out, nil
}

func (p *sqliteDetailedProvider) MessagesSince(ctx context.Context, start time.Time) ([]DetailedMessage, error) {
	if p == nil || p.db == nil {
		return nil, nil
	}
	query := `SELECT ` + sqliteTimestampExpression("COALESCE(ml.received_at, ml.timestamp)") + ` AS statistics_time,
		COALESCE(ml.platform, ''), COALESCE(NULLIF(ml.external_user_id, ''), CAST(ml.user_id AS TEXT), ''),
		COALESCE(ml.conversation_kind, ''), COALESCE(ml.target_id, 0), COALESCE(ct.name, '')
		FROM mai_messages ml
		LEFT JOIN conversation_targets ct
			ON ct.conversation_kind = ml.conversation_kind AND ct.target_id = ml.target_id
		WHERE (` + sqliteTimeCompare("ml.received_at") + ` >= ?
			OR ` + sqliteTimeCompare("ml.timestamp") + ` >= ?)`
	bound := sqliteBoundTime(start)
	rows, err := p.db.WithContext(ctx).Raw(query, bound, bound).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DetailedMessage{}
	var timestamp, platform, userID, kind, groupName string
	var targetID int64
	for rows.Next() {
		if err := rows.Scan(&timestamp, &platform, &userID, &kind, &targetID, &groupName); err != nil {
			return nil, err
		}
		statisticsTime, err := parseSQLiteDetailedTime(timestamp)
		if err != nil {
			return nil, err
		}
		item := DetailedMessage{StatisticsTime: statisticsTime, Platform: platform, UserID: userID, IsGroup: kind == "group"}
		if item.IsGroup {
			item.ChatID = fmt.Sprintf("g%d", targetID)
			item.ChatName = strings.TrimSpace(groupName)
			if item.ChatName == "" {
				item.ChatName = fmt.Sprintf("群%d", targetID)
			}
		} else {
			item.ChatID = fmt.Sprintf("u%d", targetID)
			item.ChatName = fmt.Sprintf("用户%d", targetID)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *sqliteDetailedProvider) BotAccounts(ctx context.Context) ([]DetailedBotAccount, error) {
	if p == nil || p.db == nil || !p.db.Migrator().HasTable("bot_platform_accounts") {
		return nil, nil
	}
	var rows []DetailedBotAccount
	if err := p.db.WithContext(ctx).Raw(
		"SELECT platform, account_id FROM bot_platform_accounts WHERE COALESCE(disabled, 0) = 0").Scan(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

func (p *sqliteDetailedProvider) TaskUsageSince(ctx context.Context, start time.Time) ([]DetailedTaskUsage, error) {
	if p == nil || p.db == nil || !p.db.Migrator().HasTable("model_task_usage") {
		return nil, nil
	}
	query := `SELECT ` + sqliteTimestampExpression("bucket_time") + ` AS bucket_time,
		COALESCE(task_name, ''), COALESCE(model_name, ''), COALESCE(provider_name, ''),
		COALESCE(request_count, 0), COALESCE(failure_count, 0), COALESCE(success_duration, 0)
		FROM model_task_usage WHERE ` + sqliteTimeCompare("bucket_time") + ` >= ? ORDER BY bucket_time`
	rows, err := p.db.WithContext(ctx).Raw(query, sqliteBoundTime(start)).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DetailedTaskUsage{}
	var row DetailedTaskUsage
	var bucketTime string
	for rows.Next() {
		if err := rows.Scan(&bucketTime, &row.TaskName, &row.ModelName, &row.ProviderName,
			&row.RequestCount, &row.FailureCount, &row.SuccessDuration); err != nil {
			return nil, err
		}
		row.BucketTime, err = parseSQLiteDetailedTime(bucketTime)
		if err != nil {
			continue
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *sqliteDetailedProvider) MessageCountBetween(ctx context.Context, start, end time.Time) (int64, error) {
	if p == nil || p.db == nil || !p.db.Migrator().HasTable("mai_messages") {
		return 0, nil
	}
	var count int64
	query := `SELECT COUNT(*) FROM mai_messages
		WHERE COALESCE(received_at, timestamp) >= ? AND COALESCE(received_at, timestamp) < ?
			AND (COALESCE(group_id, '') <> '' OR user_id <> 0)`
	if err := p.db.WithContext(ctx).Raw(query, sqliteBoundTime(start), sqliteBoundTime(end)).Scan(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func (p *sqliteDetailedProvider) ReplyCountBetween(ctx context.Context, start, end time.Time, toolName string) (int64, error) {
	if p == nil || p.db == nil || !p.db.Migrator().HasTable("tool_records") {
		return 0, nil
	}
	var count int64
	query := "SELECT COUNT(*) FROM tool_records WHERE " + sqliteTimeCompare("timestamp") + " >= ? AND " +
		sqliteTimeCompare("timestamp") + " < ? AND tool_name = ?"
	if err := p.db.WithContext(ctx).Raw(query, sqliteBoundTime(start), sqliteBoundTime(end), toolName).Scan(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}
