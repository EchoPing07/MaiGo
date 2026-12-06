package learners

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"MaiGo/internal/chat/session"
	"MaiGo/internal/services"

	"gorm.io/gorm"
)

var (
	// ErrJargonConflict 目标范围已存在相同内容的手动黑话
	ErrJargonConflict = errors.New("learners: 该范围中已存在相同内容的手动黑话")
	// ErrJargonContentEmpty 黑话内容为空
	ErrJargonContentEmpty = errors.New("learners: 黑话内容不能为空")
	// ErrJargonImportConflict 导入目标的黑话共享组重叠或候选重复
	ErrJargonImportConflict = errors.New("learners: 黑话导入冲突")
	// ErrJargonImportStale 导入确认期间冲突记录已变化
	ErrJargonImportStale = errors.New("learners: 黑话导入确认已失效")
	// ErrJargonContentImmutable 黑话词条名不允许原地修改
	ErrJargonContentImmutable = errors.New("learners: 词条名称无法修改，请新建词条")
)

// parseSessionCountsOrdered 按 JSON 保存顺序解析会话计数字典
//
// Go map 会丢失键顺序，而 WebUI 用第一个键作为主聊天流，必须保留原顺序
func parseSessionCountsOrdered(raw string) ([]string, map[string]int, error) {
	order := make([]string, 0)
	counts := map[string]int{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return order, counts, nil
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	token, err := decoder.Token()
	if err != nil {
		return order, counts, err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return order, counts, fmt.Errorf("session_id_dict 不是 JSON 对象")
	}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return order, counts, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return order, counts, fmt.Errorf("session_id_dict 键类型异常")
		}
		var value any
		if err := decoder.Decode(&value); err != nil {
			return order, counts, err
		}
		if _, exists := counts[key]; !exists {
			order = append(order, key)
		}
		counts[key] = toInt(value)
	}
	if _, err := decoder.Token(); err != nil {
		return order, counts, err
	}
	return order, counts, nil
}

func toInt(value any) int {
	switch v := value.(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0
		}
		return int(n)
	case string:
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &n); err != nil {
			return 0
		}
		return n
	default:
		return 0
	}
}

func normalizeJargonCreatedBy(createdBy JargonCreatedBy) JargonCreatedBy {
	switch createdBy {
	case JargonCreatedByManual, "manual", "Manual":
		return JargonCreatedByManual
	case JargonCreatedByAI, "ai", "":
		return JargonCreatedByAI
	default:
		return JargonCreatedByAI
	}
}

func sharingGroupNameMap(ctx context.Context) map[string]string {
	groups := services.ListSharingGroups(ctx)
	names := make(map[string]string, len(groups))
	for _, group := range groups {
		if _, exists := names[group.ID]; !exists {
			names[group.ID] = group.Name
		}
	}
	return names
}

func buildJargonRow(row Jargon, order []string, chatNamesByID, groupNames map[string]string) JargonWebUIRow {
	chatNames := make([]string, 0, len(order))
	for _, id := range order {
		if name := chatNamesByID[id]; name != "" {
			chatNames = append(chatNames, name)
		} else {
			chatNames = append(chatNames, truncateSessionID(id))
		}
	}
	item := JargonWebUIRow{
		ID:                 row.ID,
		Content:            row.Content,
		Meaning:            row.Meaning,
		SessionIDs:         order,
		ChatNames:          chatNames,
		Count:              row.Count,
		IsComplete:         row.IsComplete,
		IsGlobal:           row.IsGlobal,
		CreatedBy:          normalizeJargonCreatedBy(row.CreatedBy),
		CreatedTimestamp:   row.CreatedTimestamp,
		UpdatedTimestamp:   row.UpdatedTimestamp,
		ScopeKind:          row.ScopeKind,
		ScopeID:            row.ScopeID,
		BaselineID:         row.BaselineID,
		Archived:           row.Archived,
		Revision:           row.Revision,
		LastInferenceCount: row.LastInferenceCount,
		AllowUpdate:        row.AllowUpdate,
		ContributingChats:  ParseJargonContributingChats(row.ContributingChats),
	}
	switch row.ScopeKind {
	case "chat":
		if scopeID := strings.TrimSpace(row.ScopeID); scopeID != "" {
			if name := chatNamesByID[scopeID]; name != "" {
				item.ScopeName = name
			} else {
				item.ScopeName = truncateSessionID(scopeID)
			}
		}
	case "group":
		if name, ok := groupNames[row.ScopeID]; ok {
			item.ScopeName = name
		} else {
			item.ScopeName = "已删除共享组"
		}
	case "global":
		item.ScopeName = "通用词库"
	default:
		item.ScopeName = fmt.Sprintf("旧记录 #%d", row.ID)
	}
	if len(chatNames) > 0 {
		item.ChatName = chatNames[0]
	}
	isJargon := row.IsJargon != nil && *row.IsJargon
	item.IsLegacyEmptyMeaning = isJargon && strings.TrimSpace(row.Meaning) == ""
	item.JargonStatus = jargonStatus(row)
	if row.IsJargon != nil {
		value := isJargon && !item.IsLegacyEmptyMeaning
		item.IsJargon = &value
	}
	return item
}

func (s *gormWebUIStore) jargonRow(ctx context.Context, row Jargon) JargonWebUIRow {
	order, _, _ := parseSessionCountsOrdered(row.SessionIDDict)
	sessionIDs := order
	if row.ScopeKind == "chat" && strings.TrimSpace(row.ScopeID) != "" {
		sessionIDs = make([]string, 0, len(order)+1)
		sessionIDs = append(sessionIDs, order...)
		sessionIDs = append(sessionIDs, row.ScopeID)
	}
	names := s.ChatNames(ctx, sessionIDs)
	var groupNames map[string]string
	if row.ScopeKind == "group" {
		groupNames = sharingGroupNameMap(ctx)
	}
	return buildJargonRow(row, order, names, groupNames)
}

func jargonStatus(row Jargon) string {
	switch {
	case row.IsJargon == nil:
		return "pending"
	case *row.IsJargon && strings.TrimSpace(row.Meaning) == "":
		return "pending"
	case *row.IsJargon:
		return "confirmed_jargon"
	default:
		return "confirmed_not_jargon"
	}
}

// jargonListScope 组装黑话列表过滤条件
func applyJargonListFilters(query *gorm.DB, q JargonWebUIQuery) *gorm.DB {
	if search := strings.TrimSpace(q.Search); search != "" {
		query = query.Where("content LIKE ?", "%"+search+"%")
	}
	if sessionID := strings.TrimSpace(q.SessionID); sessionID != "" {
		candidates := parseSessionIDCandidates(sessionID)
		if len(candidates) > 0 {
			conditions := make([]string, 0, len(candidates))
			args := make([]any, 0, len(candidates))
			for _, candidate := range candidates {
				conditions = append(conditions, "session_id_dict LIKE ?")
				args = append(args, "%"+jsonStringLiteral(candidate)+"%")
			}
			query = query.Where(strings.Join(conditions, " OR "), args...)
		}
	}
	switch q.JargonStatus {
	case "confirmed_jargon":
		query = query.Where(effectiveJargonCondition())
	case "confirmed_not_jargon":
		query = query.Where("is_jargon IS FALSE")
	case "manual_jargon":
		query = query.Where("created_by = ?", JargonCreatedByManual)
	case "pending":
		query = query.Where("is_jargon IS NULL OR (is_jargon IS TRUE AND trim(coalesce(meaning, '')) = '')")
	case "":
		if q.IsJargon != nil {
			if *q.IsJargon {
				query = query.Where(effectiveJargonCondition())
			} else {
				query = query.Where(noJargonCondition())
			}
		}
	}
	if q.IsComplete != nil {
		query = query.Where("is_complete = ?", *q.IsComplete)
	}
	if q.GroupID != "" {
		query = query.Where("scope_kind = ? AND scope_id = ?", "group", strings.TrimSpace(q.GroupID))
	}
	query = query.Where("archived = ?", false)
	if q.IsGlobal != nil {
		query = query.Where("is_global = ?", *q.IsGlobal)
	}
	return query
}

// effectiveJargonCondition 有效黑话：is_jargon=true 且含义非空
func effectiveJargonCondition() string {
	return "(is_jargon = true AND length(trim(coalesce(meaning, ''))) > 0)"
}

// noJargonCondition 非黑话：未标记或缺少含义（含历史空含义记录）
func noJargonCondition() string {
	return "(is_jargon IS NOT TRUE OR is_jargon = false OR NOT " + effectiveJargonCondition() + ")"
}

// parseSessionIDCandidates 对齐 parse_session_id_candidates：JSON 数组取首列，否则原值
func parseSessionIDCandidates(sessionID string) []string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(sessionID), &parsed); err != nil {
		return []string{sessionID}
	}
	items, ok := parsed.([]any)
	if !ok {
		return []string{sessionID}
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if nested, ok := item.([]any); ok && len(nested) > 0 {
			out = append(out, strings.TrimSpace(fmt.Sprint(nested[0])))
		}
	}
	if len(out) == 0 {
		return []string{sessionID}
	}
	return out
}

// jsonStringLiteral 生成 JSON 键字面量（不带引号差异），用于 session_id_dict LIKE 匹配
func jsonStringLiteral(sessionID string) string {
	raw, err := json.Marshal(sessionID)
	if err != nil {
		return sessionID
	}
	return string(raw)
}

// applyJargonScopeFilter 共享组范围：session_id_dict 含任一聊天流
func applyJargonScopeFilter(query *gorm.DB, sessionIDs []string) (*gorm.DB, bool) {
	conditions := make([]string, 0, len(sessionIDs))
	args := make([]any, 0, len(sessionIDs))
	seen := make(map[string]struct{}, len(sessionIDs))
	for _, raw := range sessionIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		token := jsonStringLiteral(id)
		if _, ok := seen[token]; ok {
			continue
		}
		seen[token] = struct{}{}
		conditions = append(conditions, "session_id_dict LIKE ?")
		args = append(args, "%"+token+"%")
	}
	if len(conditions) == 0 {
		return query, false
	}
	return query.Where(strings.Join(conditions, " OR "), args...), true
}

const jargonVersionsUnion = `SELECT id,content,evidence_messages,scope_kind,scope_id,baseline_id,archived,revision,
	contributing_chats,allow_update,meaning,session_id_dict,count,is_jargon,is_complete,is_global,
	last_inference_count,created_by,created_timestamp,updated_timestamp
	FROM jargons WHERE scope_kind <> 'snapshot'
	UNION ALL
	SELECT -(member.shift+frozen.id),frozen.content,frozen.evidence_messages,'chat',member.chat,frozen.baseline_id,
	FALSE,0,frozen.contributing_chats,frozen.allow_update,frozen.meaning,frozen.session_id_dict,frozen.count,
	frozen.is_jargon,frozen.is_complete,frozen.is_global,frozen.last_inference_count,frozen.created_by,
	frozen.created_timestamp,frozen.updated_timestamp
	FROM jargons frozen JOIN jargon_snapshot_members member ON member.snapshot=frozen.scope_id
	WHERE frozen.scope_kind='snapshot' AND member.chat IS NOT NULL
	AND NOT EXISTS(SELECT 1 FROM jargons physical WHERE physical.id=-(member.shift+frozen.id))`

func (s *gormWebUIStore) ListJargonRows(ctx context.Context, q JargonWebUIQuery) ([]JargonWebUIRow, int, error) {
	query := applyJargonListFilters(s.db.WithContext(ctx).Table("("+jargonVersionsUnion+") AS jargons"), q)
	if len(q.SessionIDs) > 0 {
		scoped, ok := applyJargonScopeFilter(query, q.SessionIDs)
		if !ok {
			return []JargonWebUIRow{}, 0, nil
		}
		query = scoped
	}
	page, size := normalizePage(q.Page, q.PageSize)
	sortColumn := "updated_timestamp"
	if strings.HasPrefix(q.SortBy, "created") {
		sortColumn = "created_timestamp"
	}
	ascending := strings.HasSuffix(q.SortBy, "_asc")
	direction := "DESC"
	if ascending {
		direction = "ASC"
	}
	query = query.Order(sortColumn + " IS NULL").Order(sortColumn + " " + direction).Order("id " + direction)
	if q.Grouped {
		var allRows []Jargon
		if err := query.Find(&allRows).Error; err != nil {
			return nil, 0, err
		}
		rawGroups := make([][]Jargon, 0, len(allRows))
		indices := make(map[string]int, len(allRows))
		for _, row := range allRows {
			key := strings.ToLower(strings.TrimSpace(row.Content))
			if index, exists := indices[key]; exists {
				rawGroups[index] = append(rawGroups[index], row)
				continue
			}
			indices[key] = len(rawGroups)
			rawGroups = append(rawGroups, []Jargon{row})
		}
		totalGroups := len(rawGroups)
		start := min((page-1)*size, totalGroups)
		end := min(start+size, totalGroups)
		pageGroups := rawGroups[start:end]
		pageRowCount := 0
		for _, group := range pageGroups {
			pageRowCount += len(group)
		}
		pageRawRows := make([]Jargon, 0, pageRowCount)
		for _, group := range pageGroups {
			pageRawRows = append(pageRawRows, group...)
		}
		enriched := s.jargonRows(ctx, pageRawRows)
		grouped := make([]JargonWebUIRow, 0, len(pageGroups))
		offset := 0
		for _, group := range pageGroups {
			groupRows := enriched[offset : offset+len(group)]
			offset += len(group)
			head := groupRows[0]
			firstVersion := head
			firstVersion.ScopeIDs = []int64{head.ID}
			scopeIDs := make([]int64, len(groupRows))
			scopeVersions := make([]JargonWebUIRow, len(groupRows))
			scopeIDs[0] = head.ID
			scopeVersions[0] = firstVersion
			for i := 1; i < len(groupRows); i++ {
				scopeIDs[i] = groupRows[i].ID
				scopeVersions[i] = groupRows[i]
			}
			head.ScopeIDs = scopeIDs
			head.ScopeVersions = scopeVersions
			head.MeaningCount = len(groupRows)
			grouped = append(grouped, head)
		}
		return grouped, totalGroups, nil
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []Jargon
	if err := query.Offset((page - 1) * size).Limit(size).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return s.jargonRows(ctx, rows), int(total), nil
}

func (s *gormWebUIStore) jargonRows(ctx context.Context, rows []Jargon) []JargonWebUIRow {
	if len(rows) == 0 {
		return []JargonWebUIRow{}
	}
	sessionIDs := make([]string, 0, len(rows))
	orderedIDs := make([][]string, len(rows))
	hasGroupScope := false
	for index, row := range rows {
		orderedIDs[index], _, _ = parseSessionCountsOrdered(row.SessionIDDict)
		sessionIDs = append(sessionIDs, orderedIDs[index]...)
		if row.ScopeKind == "chat" && strings.TrimSpace(row.ScopeID) != "" {
			sessionIDs = append(sessionIDs, row.ScopeID)
		} else if row.ScopeKind == "group" {
			hasGroupScope = true
		}
	}
	names := s.ChatNames(ctx, sessionIDs)
	var groupNames map[string]string
	if hasGroupScope {
		groupNames = sharingGroupNameMap(ctx)
	}
	items := make([]JargonWebUIRow, len(rows))
	for index, row := range rows {
		items[index] = buildJargonRow(row, orderedIDs[index], names, groupNames)
	}
	return items
}

func (s *gormWebUIStore) GetJargonRow(ctx context.Context, id int64) (*JargonWebUIRow, error) {
	var row Jargon
	err := s.db.WithContext(ctx).First(&row, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && id < 0 {
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			view, readErr := readJargonSnapshotViewTx(tx, id)
			if readErr != nil {
				return readErr
			}
			if view == nil {
				return gorm.ErrRecordNotFound
			}
			row = *view
			return nil
		})
	}
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	item := s.jargonRow(ctx, row)
	return &item, nil
}

func (s *gormWebUIStore) JargonOverview(ctx context.Context) (map[string]int, error) {
	count := func(condition string) (int, error) {
		var value int64
		query := "SELECT COUNT(DISTINCT lower(trim(content))) FROM (" + jargonVersionsUnion + ") AS jargons WHERE archived=FALSE"
		if condition != "" {
			query += " AND " + condition
		}
		if err := s.db.WithContext(ctx).Raw(query).Scan(&value).Error; err != nil {
			return 0, err
		}
		return int(value), nil
	}
	total, err := count("")
	if err != nil {
		return nil, err
	}
	confirmed, err := count("is_jargon IS TRUE AND length(trim(coalesce(meaning,''))) > 0")
	if err != nil {
		return nil, err
	}
	complete, err := count("is_complete IS TRUE")
	if err != nil {
		return nil, err
	}
	return map[string]int{"total": total, "confirmed_jargon": confirmed, "complete_count": complete}, nil
}

func (s *gormWebUIStore) JargonVersions(ctx context.Context, content string, includeHistory bool) ([]JargonWebUIRow, error) {
	query := s.db.WithContext(ctx).Table("("+jargonVersionsUnion+") AS jargons").
		Where("lower(trim(content)) = lower(trim(?))", strings.TrimSpace(content))
	if !includeHistory {
		query = query.Where("archived = ?", false)
	}
	var rows []Jargon
	if err := query.Order("archived ASC").Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return s.jargonRows(ctx, rows), nil
}

func (s *gormWebUIStore) JargonStats(ctx context.Context) (JargonStats, error) {
	stats := JargonStats{TopChats: map[string]int{}}
	var counts struct {
		Total              int
		ConfirmedJargon    int
		ConfirmedNotJargon int
		Pending            int
		ManualJargon       int
		GlobalCount        int
		CompleteCount      int
	}
	query := `WITH base AS (
        SELECT content,is_jargon,meaning,allow_update,is_global,is_complete
        FROM (` + jargonVersionsUnion + `) AS jargons WHERE archived=FALSE
    ), by_term AS (
        SELECT lower(trim(content)) term,
        MAX(CASE WHEN is_jargon IS TRUE AND length(trim(coalesce(meaning,'')))>0 THEN 1 ELSE 0 END) confirmed_jargon,
        MAX(CASE WHEN is_jargon IS FALSE THEN 1 ELSE 0 END) confirmed_not_jargon,
        MAX(CASE WHEN is_jargon IS NULL OR (is_jargon IS TRUE AND length(trim(coalesce(meaning,''))) = 0) THEN 1 ELSE 0 END) pending,
        MAX(CASE WHEN allow_update IS FALSE THEN 1 ELSE 0 END) manual_jargon,
        MAX(CASE WHEN is_global IS TRUE THEN 1 ELSE 0 END) global_count,
        MAX(CASE WHEN is_complete IS TRUE THEN 1 ELSE 0 END) complete_count
        FROM base GROUP BY lower(trim(content))
    ) SELECT COUNT(*) total, COALESCE(SUM(confirmed_jargon),0) confirmed_jargon,
        COALESCE(SUM(confirmed_not_jargon),0) confirmed_not_jargon, COALESCE(SUM(pending),0) pending,
        COALESCE(SUM(manual_jargon),0) manual_jargon, COALESCE(SUM(global_count),0) global_count,
        COALESCE(SUM(complete_count),0) complete_count FROM by_term`
	if err := s.db.WithContext(ctx).Raw(query).Scan(&counts).Error; err != nil {
		return stats, err
	}
	stats.Total = counts.Total
	stats.ConfirmedJargon = counts.ConfirmedJargon
	stats.ConfirmedNotJargon = counts.ConfirmedNotJargon
	stats.Pending = counts.Pending
	stats.ManualJargon = counts.ManualJargon
	stats.GlobalCount = counts.GlobalCount
	stats.CompleteCount = counts.CompleteCount
	var weights []struct {
		SessionIDDict string
		Weight        int
	}
	weightQuery := `WITH members AS (
            SELECT snapshot,count(*) n FROM jargon_snapshot_members WHERE chat IS NOT NULL GROUP BY snapshot
        ), taken AS (
            SELECT -fork.id-m.shift AS source,count(*) n FROM jargons fork
            JOIN jargon_snapshot_members m ON m.end_id=(
                SELECT min(end_id) FROM jargon_snapshot_members WHERE end_id>=-fork.id)
            WHERE fork.id<0 AND m.chat IS NOT NULL GROUP BY source
        )
        SELECT session_id_dict,1 weight FROM jargons WHERE archived=FALSE
        UNION ALL
        SELECT f.session_id_dict,m.n-COALESCE(t.n,0) FROM members m
        JOIN jargons f ON f.scope_kind='snapshot' AND f.scope_id=m.snapshot
        LEFT JOIN taken t ON t.source=f.id WHERE m.n>COALESCE(t.n,0)`
	if err := s.db.WithContext(ctx).Raw(weightQuery).Scan(&weights).Error; err != nil {
		return stats, err
	}
	counter := map[string]int{}
	for _, entry := range weights {
		order, _, err := parseSessionCountsOrdered(entry.SessionIDDict)
		if err != nil {
			continue
		}
		for _, sessionID := range order {
			counter[sessionID] += entry.Weight
		}
	}
	stats.ChatCount = len(counter)
	stats.TopChats = topN(counter, 5)
	return stats, nil
}

func (s *gormWebUIStore) JargonChats(ctx context.Context, includeEmpty bool) ([]JargonChat, error) {
	localTerms := map[string]map[string]struct{}{}
	var localRows []struct {
		ScopeID string
		Term    string
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT scope_id,lower(trim(content)) term FROM jargons
        WHERE archived=FALSE AND scope_kind='chat'`).Scan(&localRows).Error; err != nil {
		return nil, err
	}
	localSeen := map[string]struct{}{}
	for _, row := range localRows {
		localSeen[row.ScopeID] = struct{}{}
		if localTerms[row.ScopeID] == nil {
			localTerms[row.ScopeID] = map[string]struct{}{}
		}
		localTerms[row.ScopeID][row.Term] = struct{}{}
	}
	globalTerms := map[string]struct{}{}
	var globalRows []string
	if err := s.db.WithContext(ctx).Raw(`SELECT DISTINCT lower(trim(content)) FROM jargons
        WHERE archived=FALSE AND scope_kind='global'`).Scan(&globalRows).Error; err != nil {
		return nil, err
	}
	for _, term := range globalRows {
		globalTerms[term] = struct{}{}
	}
	groupTerms := map[string]map[string]struct{}{}
	var groupRows []struct {
		ScopeID string
		Term    string
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT scope_id,lower(trim(content)) term FROM jargons
        WHERE archived=FALSE AND scope_kind='group'`).Scan(&groupRows).Error; err != nil {
		return nil, err
	}
	for _, row := range groupRows {
		if groupTerms[row.ScopeID] == nil {
			groupTerms[row.ScopeID] = map[string]struct{}{}
		}
		groupTerms[row.ScopeID][row.Term] = struct{}{}
	}
	snapshotTerms := map[string]map[string]struct{}{}
	snapshotChats := map[string]struct{}{}
	var snapshotRows []struct {
		Chat string
		Term string
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT m.chat chat,lower(trim(f.content)) term FROM jargons f
        JOIN jargon_snapshot_members m ON m.snapshot=f.scope_id
        WHERE f.scope_kind='snapshot' AND m.chat IS NOT NULL`).Scan(&snapshotRows).Error; err != nil {
		return nil, err
	}
	for _, row := range snapshotRows {
		snapshotChats[row.Chat] = struct{}{}
		if snapshotTerms[row.Chat] == nil {
			snapshotTerms[row.Chat] = map[string]struct{}{}
		}
		snapshotTerms[row.Chat][row.Term] = struct{}{}
	}
	hiddenTerms := map[string]map[string]struct{}{}
	var hiddenRows []struct {
		Chat string
		Term string
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT m.chat chat,lower(trim(f.content)) term FROM jargons fork
        JOIN jargon_snapshot_members m ON m.end_id=(
            SELECT min(end_id) FROM jargon_snapshot_members WHERE end_id>=-fork.id)
        JOIN jargons f ON f.id=-fork.id-m.shift AND f.scope_id=m.snapshot
        WHERE fork.id<0 AND m.chat IS NOT NULL`).Scan(&hiddenRows).Error; err != nil {
		return nil, err
	}
	for _, row := range hiddenRows {
		if hiddenTerms[row.Chat] == nil {
			hiddenTerms[row.Chat] = map[string]struct{}{}
		}
		hiddenTerms[row.Chat][row.Term] = struct{}{}
	}
	sharedGroups := map[string][]string{}
	for _, group := range services.ListSharingGroups(ctx) {
		if !group.Enabled || !group.Capabilities["jargon"] {
			continue
		}
		if _, exists := groupTerms[group.ID]; !exists {
			continue
		}
		for _, sessionID := range group.ResolvedIDs {
			sharedGroups[sessionID] = append(sharedGroups[sessionID], group.ID)
		}
	}
	var records []chatsession.Record
	if err := s.db.WithContext(ctx).Find(&records).Error; err != nil {
		return nil, err
	}
	known := make(map[string]struct{}, len(records)+len(localSeen)+len(snapshotChats))
	for id := range localSeen {
		known[id] = struct{}{}
	}
	for id := range snapshotChats {
		known[id] = struct{}{}
	}
	for _, record := range records {
		known[record.SessionID] = struct{}{}
	}
	counts := make(map[string]int, len(known))
	for id := range known {
		shared := make(map[string]struct{}, len(globalTerms))
		for term := range globalTerms {
			shared[term] = struct{}{}
		}
		ownedGroupTerms := map[string]struct{}{}
		for _, groupID := range sharedGroups[id] {
			for term := range groupTerms[groupID] {
				shared[term] = struct{}{}
				ownedGroupTerms[term] = struct{}{}
			}
		}
		for term := range snapshotTerms[id] {
			shared[term] = struct{}{}
		}
		for term := range hiddenTerms[id] {
			if _, isGlobal := globalTerms[term]; isGlobal {
				continue
			}
			if _, isGroup := ownedGroupTerms[term]; isGroup {
				continue
			}
			delete(shared, term)
		}
		local := localTerms[id]
		overlap := 0
		for term := range local {
			if _, exists := shared[term]; exists {
				overlap++
			}
		}
		counts[id] = len(local) + len(shared) - overlap
	}
	byID := make(map[string]JargonChat, len(records)+len(known))
	for _, rec := range records {
		if !includeEmpty && counts[rec.SessionID] == 0 {
			continue
		}
		chat := JargonChat{
			SessionID:   rec.SessionID,
			ChatName:    displayNameForRecord(&rec),
			Platform:    strings.TrimSpace(rec.Platform),
			JargonCount: counts[rec.SessionID],
			IsGroup:     rec.IsGroup(),
		}
		if rec.AccountID != nil {
			chat.AccountID = strings.TrimSpace(*rec.AccountID)
		}
		if rec.GroupID != nil {
			chat.TargetID = strings.TrimSpace(*rec.GroupID)
		} else if rec.UserID != nil {
			chat.TargetID = strings.TrimSpace(*rec.UserID)
		}
		if chat.ChatName == "" {
			chat.ChatName = truncateSessionID(rec.SessionID)
		}
		byID[chat.SessionID] = chat
	}
	for id := range known {
		if _, ok := byID[id]; ok {
			continue
		}
		byID[id] = JargonChat{SessionID: id, ChatName: truncateSessionID(id), JargonCount: counts[id]}
	}
	result := make([]JargonChat, 0, len(byID))
	for _, chat := range byID {
		result = append(result, chat)
	}
	latestIDs := make([]string, 0, len(byID))
	for id := range byID {
		latestIDs = append(latestIDs, id)
	}
	latest := s.latestMessageTimes(ctx, latestIDs)
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].ChatName != result[j].ChatName {
			return result[i].ChatName < result[j].ChatName
		}
		return result[i].SessionID < result[j].SessionID
	})
	sort.SliceStable(result, func(i, j int) bool {
		ti, okI := latest[result[i].SessionID]
		tj, okJ := latest[result[j].SessionID]
		if okI != okJ {
			return okI
		}
		return ti.After(tj)
	})
	return result, nil
}

func (s *gormWebUIStore) CreateJargonRow(ctx context.Context, in JargonCreateInput) (*JargonWebUIRow, error) {
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return nil, ErrJargonContentEmpty
	}
	meaning := strings.TrimSpace(in.Meaning)
	scopeKind, scopeID := "chat", ""
	if in.IsGlobal {
		scopeKind = "global"
	} else if strings.TrimSpace(in.GroupID) != "" {
		scopeKind, scopeID = "group", strings.TrimSpace(in.GroupID)
		valid := false
		for _, group := range services.ListSharingGroups(ctx) {
			if group.ID == scopeID && group.Enabled && group.Capabilities["jargon"] {
				valid = true
				break
			}
		}
		if !valid || len(in.SessionIDs) != 0 {
			return nil, fmt.Errorf("请选择启用黑话的共享组")
		}
	}
	if scopeKind == "chat" {
		if len(in.SessionIDs) != 1 {
			return nil, fmt.Errorf("聊天释义必须属于一个聊天")
		}
		scopeID = in.SessionIDs[0]
	}
	var created Jargon
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if scopeKind == "chat" || scopeKind == "group" {
			if scopeKind == "chat" {
				if err := materializeJargonScopeTx(tx, "chat", scopeID); err != nil {
					return err
				}
			} else if err := materializeJargonScopeTx(tx, "group", scopeID); err != nil {
				return err
			}
		}
		var same []Jargon
		if err := tx.Where("lower(trim(content)) = lower(trim(?)) AND scope_kind = ? AND scope_id = ? AND archived = ?", content, scopeKind, scopeID, false).Find(&same).Error; err != nil {
			return err
		}
		for _, row := range same {
			if normalizeJargonCreatedBy(row.CreatedBy) == JargonCreatedByManual || !row.AllowUpdate {
				return ErrJargonConflict
			}
		}
		for i := range same {
			row := same[i]
			if err := materializeJargonIDTx(tx, row.ID); err != nil {
				return err
			}
			if normalizeJargonCreatedBy(row.CreatedBy) != JargonCreatedByAI {
				continue
			}
			if row.ScopeKind != scopeKind || row.ScopeID != scopeID || row.Archived {
				continue
			}
			row.Archived = true
			row.Revision++
			if err := tx.Save(&row).Error; err != nil {
				return err
			}
		}
		now := time.Now()
		dict := map[string]int{}
		for _, id := range in.SessionIDs {
			dict[id] = 1
		}
		raw, err := encodeSessionCounts(dict)
		if err != nil {
			return err
		}
		isJargon := meaning != ""
		var decision *bool
		if isJargon {
			decision = &isJargon
		}
		created = Jargon{
			Content:          content,
			Meaning:          meaning,
			SessionIDDict:    raw,
			Count:            0,
			IsJargon:         decision,
			IsComplete:       false,
			IsGlobal:         in.IsGlobal,
			CreatedBy:        JargonCreatedByManual,
			CreatedTimestamp: now,
			UpdatedTimestamp: now,
			ScopeKind:        scopeKind,
			ScopeID:          scopeID,
			AllowUpdate:      in.IsGlobal,
		}
		return tx.Create(&created).Error
	})
	if err != nil {
		return nil, err
	}
	item := s.jargonRow(ctx, created)
	return &item, nil
}

func jargonScopesOverlap(row Jargon, targetSessionIDs map[string]struct{}, targetIsGlobal bool) bool {
	if targetIsGlobal || row.IsGlobal {
		return true
	}
	order, _, err := parseSessionCountsOrdered(row.SessionIDDict)
	if err != nil {
		return false
	}
	for _, id := range order {
		if _, ok := targetSessionIDs[id]; ok {
			return true
		}
	}
	return false
}

func (s *gormWebUIStore) UpdateJargonRow(ctx context.Context, id int64, in JargonUpdateInput) (*JargonWebUIRow, error) {
	if id < 0 && len(in.AllScopeRevisions) == 0 {
		var result *JargonWebUIRow
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := materializeJargonIDTx(tx, id); err != nil {
				return err
			}
			if err := updateMaterializedJargonTx(tx, id, in); err != nil {
				return err
			}
			var row Jargon
			if err := tx.First(&row, id).Error; err != nil {
				return err
			}
			item := s.jargonRow(ctx, row)
			result = &item
			return nil
		})
		return result, err
	}
	if len(in.AllScopeRevisions) > 0 {
		if _, ok := in.AllScopeRevisions[id]; !ok {
			return nil, ErrJargonRevisionConflict
		}
		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			ids := make([]int64, 0, len(in.AllScopeRevisions))
			for versionID := range in.AllScopeRevisions {
				ids = append(ids, versionID)
			}
			for _, versionID := range ids {
				if err := materializeJargonIDTx(tx, versionID); err != nil {
					return err
				}
			}
			var rows []Jargon
			if err := tx.Where("id IN ? AND archived = ?", ids, false).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) != len(ids) {
				return ErrJargonRevisionConflict
			}
			for _, row := range rows {
				if row.Revision != in.AllScopeRevisions[row.ID] {
					return ErrJargonRevisionConflict
				}
				if in.Meaning != nil || in.HasMeaning {
					row.Meaning = ""
					if in.Meaning != nil {
						row.Meaning = strings.TrimSpace(*in.Meaning)
					}
				}
				if in.IsJargon != nil || in.HasIsJargon {
					if in.IsJargon == nil {
						row.IsJargon = nil
					} else {
						value := *in.IsJargon
						row.IsJargon = &value
					}
				}
				if in.AllowUpdate != nil {
					row.AllowUpdate = *in.AllowUpdate
				}
				row.Revision++
				row.UpdatedTimestamp = time.Now()
				if err := tx.Save(&row).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return s.GetJargonRow(ctx, id)
	}
	var row Jargon
	if err := s.db.WithContext(ctx).First(&row, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	changed := false
	if in.ExpectedRevision != nil && row.Revision != *in.ExpectedRevision {
		return nil, ErrJargonRevisionConflict
	}
	if row.ScopeKind != "" && (in.HasSessionIDs || in.HasSessionID || (in.IsGlobal != nil && *in.IsGlobal != row.IsGlobal)) {
		return nil, ErrJargonScopeChangeRequired
	}
	setSessionCount := func(ids []string) error {
		countValue := row.Count
		if countValue < 1 {
			countValue = 1
		}
		dict := make(map[string]int, len(ids))
		for _, id := range ids {
			dict[id] = countValue
		}
		raw, err := encodeSessionCounts(dict)
		if err != nil {
			return err
		}
		row.SessionIDDict = raw
		return nil
	}
	switch {
	case in.HasSessionIDs:
		if err := setSessionCount(in.SessionIDs); err != nil {
			return nil, err
		}
		changed = true
	case in.HasSessionID && in.SessionID != nil:
		if err := setSessionCount([]string{*in.SessionID}); err != nil {
			return nil, err
		}
		changed = true
	}
	if in.Content != nil {
		content := strings.TrimSpace(*in.Content)
		if content == "" {
			return nil, ErrJargonContentEmpty
		}
		if content != row.Content {
			return nil, ErrJargonContentImmutable
		}
	}
	if in.Meaning != nil || in.HasMeaning {
		if in.Meaning == nil {
			row.Meaning = ""
		} else {
			row.Meaning = strings.TrimSpace(*in.Meaning)
		}
		changed = true
	}
	if in.IsGlobal != nil {
		row.IsGlobal = *in.IsGlobal
		if row.IsGlobal {
			row.ScopeKind = "global"
			row.ScopeID = ""
			row.AllowUpdate = true
			row.IsComplete = false
		}
		changed = true
	}
	if in.IsJargon != nil || in.HasIsJargon {
		if in.IsJargon == nil {
			row.IsJargon = nil
		} else {
			isJargon := *in.IsJargon
			row.IsJargon = &isJargon
		}
		changed = true
	}
	if in.CreatedBy != nil {
		row.CreatedBy = *in.CreatedBy
		if in.AllowUpdate == nil {
			row.AllowUpdate = row.CreatedBy != JargonCreatedByManual
		}
		changed = true
	}
	if in.AllowUpdate != nil {
		row.AllowUpdate = *in.AllowUpdate
		changed = true
	}
	if row.ScopeKind == "global" && row.AllowUpdate {
		row.IsComplete = false
	}
	if changed {
		row.UpdatedTimestamp = time.Now()
		previousRevision := row.Revision
		row.Revision++
		result := s.db.WithContext(ctx).Model(&Jargon{}).
			Where("id = ? AND archived = ? AND revision = ?", row.ID, false, previousRevision).
			Updates(map[string]any{
				"content": row.Content, "meaning": row.Meaning, "session_id_dict": row.SessionIDDict,
				"is_global": row.IsGlobal, "scope_kind": row.ScopeKind, "scope_id": row.ScopeID,
				"is_jargon": row.IsJargon, "created_by": row.CreatedBy, "allow_update": row.AllowUpdate,
				"is_complete": row.IsComplete, "revision": row.Revision, "updated_timestamp": row.UpdatedTimestamp,
			})
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected == 0 {
			return nil, ErrJargonRevisionConflict
		}
	}
	item := s.jargonRow(ctx, row)
	return &item, nil
}

func (s *gormWebUIStore) DeleteJargonRows(ctx context.Context, ids []int64) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	deleted := int64(0)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, id := range ids {
			if err := materializeJargonIDTx(tx, id); err != nil {
				return err
			}
		}
		res := tx.Model(&Jargon{}).Where("id IN ? AND archived = ?", ids, false).
			Updates(map[string]any{"archived": true, "revision": gorm.Expr("revision + 1"), "updated_timestamp": time.Now()})
		if res.Error != nil {
			return res.Error
		}
		deleted = res.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return int(deleted), nil
}

func (s *gormWebUIStore) SetJargonStatus(ctx context.Context, ids []int64, isJargon bool) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	updated := int64(0)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, id := range ids {
			if err := materializeJargonIDTx(tx, id); err != nil {
				return err
			}
		}
		res := tx.Model(&Jargon{}).Where("id IN ? AND archived = ?", ids, false).
			Updates(map[string]any{"is_jargon": isJargon, "revision": gorm.Expr("revision + 1"), "updated_timestamp": time.Now()})
		if res.Error != nil {
			return res.Error
		}
		updated = res.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}
	return int(updated), nil
}

type jargonScopeKey struct {
	kind string
	id   string
}

func (s *gormWebUIStore) jargonImportOwners(tx *gorm.DB, in JargonImportInput) (map[jargonScopeKey]struct{}, error) {
	owners := make(map[jargonScopeKey]struct{})
	if in.IsGlobal {
		owners[jargonScopeKey{kind: "global"}] = struct{}{}
		return owners, nil
	}
	for _, chat := range in.TargetSessionIDs {
		chat = strings.TrimSpace(chat)
		if chat == "" {
			continue
		}
		groups, err := services.ResolveJargonMembershipGroupsTx(tx, chat)
		if err != nil {
			return nil, err
		}
		if len(groups) > 1 {
			return nil, ErrJargonImportConflict
		}
		if len(groups) == 1 {
			owners[jargonScopeKey{kind: "group", id: groups[0]}] = struct{}{}
		} else {
			owners[jargonScopeKey{kind: "chat", id: chat}] = struct{}{}
		}
	}
	return owners, nil
}

func (s *gormWebUIStore) findJargonImportConflicts(ctx context.Context, tx *gorm.DB, content string, owners map[jargonScopeKey]struct{}) ([]Jargon, error) {
	chats := make([]string, 0)
	groups := make([]string, 0)
	global := false
	for owner := range owners {
		switch owner.kind {
		case "chat":
			chats = append(chats, owner.id)
		case "group":
			groups = append(groups, owner.id)
		case "global":
			global = true
		}
	}
	if len(chats) == 0 && len(groups) == 0 && !global {
		return nil, nil
	}
	sort.Strings(chats)
	sort.Strings(groups)
	parts := make([]string, 0, 3)
	args := make([]any, 0)
	if len(chats) > 0 {
		parts = append(parts, "scope_kind='chat' AND scope_id IN ("+sqlPlaceholders(len(chats))+")")
		for _, chat := range chats {
			args = append(args, chat)
		}
	}
	if len(groups) > 0 {
		parts = append(parts, "scope_kind='group' AND scope_id IN ("+sqlPlaceholders(len(groups))+")")
		for _, group := range groups {
			args = append(args, group)
		}
	}
	if global {
		parts = append(parts, "scope_kind='global'")
	}
	query := tx.WithContext(ctx).Table("("+jargonVersionsUnion+") AS jargons").
		Where("archived = ?", false).
		Where("lower(trim(content)) = lower(trim(?))", content).
		Where("("+strings.Join(parts, " OR ")+")", args...)
	var rows []Jargon
	if err := query.Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

func sqlPlaceholders(count int) string {
	if count <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

func (s *gormWebUIStore) jargonConflictRecord(ctx context.Context, tx *gorm.DB, row Jargon) JargonConflictRecord {
	record := JargonConflictRecord{ID: row.ID, Meaning: row.Meaning, IsGlobal: row.IsGlobal}
	if row.ScopeKind == "chat" {
		record.SessionIDs = []string{row.ScopeID}
	}
	if row.ScopeKind == "group" {
		var name string
		if err := tx.WithContext(ctx).Table("sharing_groups").Select("name").Where("id = ?", row.ScopeID).Scan(&name).Error; err == nil && name != "" {
			record.GroupName = &name
		}
	}
	return record
}

func (s *gormWebUIStore) jargonConflictRecords(ctx context.Context, tx *gorm.DB, rows []Jargon) []JargonConflictRecord {
	records := make([]JargonConflictRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, s.jargonConflictRecord(ctx, tx, row))
	}
	return records
}

func jargonConflictRecordsEqual(left, right []JargonConflictRecord) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		a, b := left[index], right[index]
		if a.ID != b.ID || a.Meaning != b.Meaning || a.IsGlobal != b.IsGlobal ||
			len(a.SessionIDs) != len(b.SessionIDs) || !sameStrings(a.SessionIDs, b.SessionIDs) {
			return false
		}
		if (a.GroupName == nil) != (b.GroupName == nil) {
			return false
		}
		if a.GroupName != nil && *a.GroupName != *b.GroupName {
			return false
		}
	}
	return true
}

func sameStrings(left, right []string) bool {
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func applyJargonImportMeaning(row *Jargon, item JargonImportItem, merge bool) {
	row.Revision++
	incoming := strings.TrimSpace(item.Meaning)
	if merge {
		existing := strings.TrimRight(row.Meaning, " \t\r\n")
		if incoming != "" && incoming != strings.TrimSpace(existing) && !strings.HasSuffix(existing, "\n\n"+incoming) {
			if existing == "" {
				row.Meaning = incoming
			} else {
				row.Meaning = existing + "\n\n" + incoming
			}
		}
	} else {
		row.Meaning = incoming
	}
	row.IsJargon = item.IsJargon
	if item.IsJargon != nil && *item.IsJargon && strings.TrimSpace(row.Meaning) == "" {
		row.IsJargon = nil
	}
	row.CreatedBy = JargonCreatedByManual
	if item.AllowUpdate != nil {
		row.AllowUpdate = *item.AllowUpdate
	} else if row.ScopeKind != "global" {
		row.AllowUpdate = false
	}
	row.UpdatedTimestamp = time.Now()
}

func (s *gormWebUIStore) linkJargonImportEvidence(ctx context.Context, tx *gorm.DB, item JargonImportItem, rows []Jargon) error {
	if strings.TrimSpace(item.Excerpt) == "" || len(rows) == 0 {
		return nil
	}
	now := time.Now()
	event := JargonLearningRecord{Content: item.Content, ScopeKind: "import", Excerpt: item.Excerpt, RecordedAt: &now}
	if err := tx.Create(&event).Error; err != nil {
		return err
	}
	allNonGlobal := true
	for _, row := range rows {
		if row.ScopeKind == "global" {
			allNonGlobal = false
		}
		if err := tx.Create(&JargonEvidenceLink{JargonID: row.ID, RecordID: event.ID}).Error; err != nil {
			return err
		}
	}
	if allNonGlobal {
		return attachCommonJargonLearningTx(tx, event)
	}
	return nil
}

func (s *gormWebUIStore) PreviewJargonImport(ctx context.Context, in JargonImportInput) ([]JargonImportConflict, error) {
	result := make([]JargonImportConflict, 0)
	seen := make(map[string]struct{})
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		owners, err := s.jargonImportOwners(tx, in)
		if err != nil {
			return err
		}
		for _, item := range in.Items {
			content := strings.TrimSpace(item.Content)
			key := strings.ToLower(content)
			if content == "" {
				continue
			}
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			rows, err := s.findJargonImportConflicts(ctx, tx, content, owners)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				continue
			}
			result = append(result, JargonImportConflict{Content: content, Records: s.jargonConflictRecords(ctx, tx, rows)})
		}
		return nil
	})
	return result, err
}

func (s *gormWebUIStore) ImportJargons(ctx context.Context, in JargonImportInput) (ImportResult, error) {
	var result ImportResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		owners, err := s.jargonImportOwners(tx, in)
		if err != nil {
			return err
		}
		replacements := in.Replacements
		if replacements == nil {
			replacements = map[string][]JargonConflictRecord{}
		}
		if in.Reviewed {
			seen := make(map[string]struct{}, len(in.Items))
			for _, item := range in.Items {
				key := strings.ToLower(strings.TrimSpace(item.Content))
				if _, exists := seen[key]; exists {
					return fmt.Errorf("%w: 所选候选包含同名词条，请修改后再导入", ErrJargonImportConflict)
				}
				seen[key] = struct{}{}
			}
		}
		for _, item := range in.Items {
			content := strings.TrimSpace(item.Content)
			if content == "" {
				result.Failed++
				continue
			}
			meaning := strings.TrimSpace(item.Meaning)
			conflicts, err := s.findJargonImportConflicts(ctx, tx, content, owners)
			if err != nil {
				return err
			}
			remaining := cloneScopeKeys(owners)
			importedRows := make([]Jargon, 0)
			if in.Reviewed {
				if _, skip := in.ReviewedSkips[content]; skip {
					result.Skipped++
					continue
				}
				expected, hasMerge := in.Merges[content]
				if !hasMerge {
					expected = replacements[content]
				}
				if !jargonConflictRecordsEqual(expected, s.jargonConflictRecords(ctx, tx, conflicts)) {
					return fmt.Errorf("%w: 「%s」的冲突记录已变化，请重新导入并确认", ErrJargonImportStale, content)
				}
				if len(conflicts) > 0 {
					ids := jargonIDs(conflicts)
					if err := MaterializeJargonIDsTx(tx, ids); err != nil {
						return err
					}
					reloaded, err := s.reloadJargonRows(ctx, tx, ids)
					if err != nil {
						return err
					}
					for index := range reloaded {
						applyJargonImportMeaning(&reloaded[index], item, hasMerge)
						if err := tx.Save(&reloaded[index]).Error; err != nil {
							return err
						}
					}
					importedRows = append(importedRows, reloaded...)
					remaining = removeScopeKeys(remaining, reloaded)
					if in.IsGlobal || len(remaining) == 0 {
						if err := s.linkJargonImportEvidence(ctx, tx, item, importedRows); err != nil {
							return err
						}
						result.Imported++
						continue
					}
					conflicts = nil
				}
			}
			if len(conflicts) > 0 && in.ConflictStrategy == "skip" {
				result.Skipped++
				continue
			}
			if in.ConflictStrategy == "overwrite" && len(conflicts) > 0 {
				ids := jargonIDs(conflicts)
				if err := MaterializeJargonIDsTx(tx, ids); err != nil {
					return err
				}
				reloaded, err := s.reloadJargonRows(ctx, tx, ids)
				if err != nil {
					return err
				}
				for index := range reloaded {
					applyJargonImportMeaning(&reloaded[index], item, false)
					if err := tx.Save(&reloaded[index]).Error; err != nil {
						return err
					}
				}
				importedRows = append(importedRows, reloaded...)
				remaining = removeScopeKeys(remaining, reloaded)
				if in.IsGlobal || len(remaining) == 0 {
					if err := s.linkJargonImportEvidence(ctx, tx, item, importedRows); err != nil {
						return err
					}
					result.Imported++
					continue
				}
			}
			scopes := sortedScopeKeys(remaining)
			for _, scope := range scopes {
				count := item.Count
				if count < 0 {
					count = 0
				}
				dict := map[string]int{}
				if scope.kind == "chat" {
					perSession := item.Count
					if perSession < 1 {
						perSession = 1
					}
					dict[scope.id] = perSession
				}
				raw, err := encodeSessionCounts(dict)
				if err != nil {
					return err
				}
				var isJargon *bool
				if item.IsJargon != nil {
					value := *item.IsJargon
					if !(value && meaning == "") {
						isJargon = &value
					}
				}
				now := time.Now()
				row := Jargon{
					Content: content, Meaning: meaning, SessionIDDict: raw, Count: count,
					IsJargon: isJargon, IsComplete: item.IsComplete && !in.IsGlobal, IsGlobal: in.IsGlobal,
					CreatedBy: JargonCreatedByManual, CreatedTimestamp: now, UpdatedTimestamp: now,
					ScopeKind: scope.kind, ScopeID: scope.id,
					AllowUpdate: allowUpdateValue(item.AllowUpdate, in.IsGlobal),
				}
				if err := tx.Create(&row).Error; err != nil {
					return err
				}
				importedRows = append(importedRows, row)
			}
			if err := s.linkJargonImportEvidence(ctx, tx, item, importedRows); err != nil {
				return err
			}
			result.Imported++
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	return result, nil
}

func allowUpdateValue(value *bool, fallback bool) bool {
	if value != nil {
		return *value
	}
	return fallback
}

func jargonIDs(rows []Jargon) []int64 {
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

func (s *gormWebUIStore) reloadJargonRows(ctx context.Context, tx *gorm.DB, ids []int64) ([]Jargon, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []Jargon
	if err := tx.WithContext(ctx).Where("id IN ?", ids).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

func cloneScopeKeys(source map[jargonScopeKey]struct{}) map[jargonScopeKey]struct{} {
	result := make(map[jargonScopeKey]struct{}, len(source))
	for key := range source {
		result[key] = struct{}{}
	}
	return result
}

func removeScopeKeys(source map[jargonScopeKey]struct{}, rows []Jargon) map[jargonScopeKey]struct{} {
	for _, row := range rows {
		delete(source, jargonScopeKey{kind: row.ScopeKind, id: row.ScopeID})
	}
	return source
}

func sortedScopeKeys(source map[jargonScopeKey]struct{}) []jargonScopeKey {
	keys := make([]jargonScopeKey, 0, len(source))
	for key := range source {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].kind != keys[j].kind {
			return keys[i].kind < keys[j].kind
		}
		return keys[i].id < keys[j].id
	})
	return keys
}

func (s *gormWebUIStore) ExportJargons(ctx context.Context, q JargonExportQuery) ([]JargonExportRow, error) {
	query, ok := s.jargonExportBase(ctx, q)
	if !ok {
		return []JargonExportRow{}, nil
	}
	var rows []Jargon
	if err := query.Order("count DESC").Order("id DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	owners := make([][]string, len(rows))
	groupNames := make(map[string]*string)
	ids := make([]string, 0)
	for index, row := range rows {
		switch row.ScopeKind {
		case "chat":
			owners[index] = []string{row.ScopeID}
		case "group":
			members, err := services.ResolveJargonGroupMembersTx(s.db.WithContext(ctx), row.ScopeID)
			if err != nil {
				return nil, err
			}
			owners[index] = members
			if _, exists := groupNames[row.ScopeID]; !exists {
				var name string
				if err := s.db.WithContext(ctx).Table("sharing_groups").Select("name").Where("id = ?", row.ScopeID).Scan(&name).Error; err == nil && name != "" {
					groupNames[row.ScopeID] = &name
				} else {
					groupNames[row.ScopeID] = nil
				}
			}
		}
		if q.IncludeChatInfo {
			ids = append(ids, owners[index]...)
		}
	}
	chatSessions := map[string]chatsession.Record{}
	if q.IncludeChatInfo && len(ids) > 0 {
		var records []chatsession.Record
		if err := s.db.WithContext(ctx).Where("session_id IN ?", ids).Find(&records).Error; err != nil {
			return nil, err
		}
		for _, rec := range records {
			chatSessions[rec.SessionID] = rec
		}
	}
	out := make([]JargonExportRow, 0, len(rows))
	for index, row := range rows {
		item := JargonExportRow{
			Content:     row.Content,
			Meaning:     row.Meaning,
			Count:       row.Count,
			IsJargon:    row.IsJargon,
			IsComplete:  row.IsComplete,
			IsGlobal:    row.IsGlobal,
			CreatedBy:   normalizeJargonCreatedBy(row.CreatedBy),
			ScopeKind:   row.ScopeKind,
			AllowUpdate: row.AllowUpdate,
		}
		if row.ScopeKind == "group" {
			item.GroupName = groupNames[row.ScopeID]
		}
		if q.IncludeChatInfo {
			_, counts, err := parseSessionCountsOrdered(row.SessionIDDict)
			if err != nil {
				counts = map[string]int{}
			}
			sortedOwners := append([]string(nil), owners[index]...)
			sort.Strings(sortedOwners)
			item.Targets = make([]JargonTarget, 0, len(sortedOwners))
			for _, id := range sortedOwners {
				rec, ok := chatSessions[id]
				if !ok {
					continue
				}
				if target, ok := chatSessionExportTarget(rec, counts[id]); ok {
					item.Targets = append(item.Targets, target)
				}
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *gormWebUIStore) jargonExportBase(ctx context.Context, q JargonExportQuery) (*gorm.DB, bool) {
	query := s.db.WithContext(ctx).Table("("+jargonVersionsUnion+") AS jargons").Where("archived = ?", false)
	if q.HasGroupID {
		query = query.Where("scope_kind = ? AND scope_id = ?", "group", strings.TrimSpace(q.GroupID))
	} else if q.HasSessionIDs {
		scoped, ok := applyJargonScopeFilter(query, q.SessionIDs)
		if !ok {
			return nil, false
		}
		query = scoped
	}
	if q.HasIDs {
		query = query.Where("id IN ?", uniqueInt64IDs(q.IDs))
	}
	return query, true
}

func (s *gormWebUIStore) MissingJargonIDs(ctx context.Context, q JargonExportQuery) ([]int64, error) {
	if !q.HasIDs {
		return nil, nil
	}
	base, ok := s.jargonExportBase(ctx, q)
	if !ok {
		return uniqueInt64IDs(q.IDs), nil
	}
	var foundIDs []int64
	if err := base.Pluck("id", &foundIDs).Error; err != nil {
		return nil, err
	}
	found := make(map[int64]struct{}, len(foundIDs))
	for _, id := range foundIDs {
		found[id] = struct{}{}
	}
	missing := MissingSignedIDs(uniqueInt64IDs(q.IDs), found)
	sort.Slice(missing, func(i, j int) bool { return missing[i] < missing[j] })
	return missing, nil
}

func uniqueInt64IDs(ids []int64) []int64 {
	out := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func MissingSignedIDs(want []int64, found map[int64]struct{}) []int64 {
	missing := make([]int64, 0, len(want))
	for _, id := range want {
		if _, ok := found[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing
}

func chatSessionExportTarget(rec chatsession.Record, count int) (JargonTarget, bool) {
	platform := strings.TrimSpace(rec.Platform)
	accountID := ""
	if rec.AccountID != nil {
		accountID = strings.TrimSpace(*rec.AccountID)
	}
	scope := ""
	if rec.Scope != nil {
		scope = strings.TrimSpace(*rec.Scope)
	}
	if rec.GroupID != nil && strings.TrimSpace(*rec.GroupID) != "" {
		return JargonTarget{Platform: platform, ID: strings.TrimSpace(*rec.GroupID), Type: "group", AccountID: accountID, Scope: scope, Count: count}, true
	}
	if rec.UserID != nil && strings.TrimSpace(*rec.UserID) != "" {
		return JargonTarget{Platform: platform, ID: strings.TrimSpace(*rec.UserID), Type: "private", AccountID: accountID, Scope: scope, Count: count}, true
	}
	return JargonTarget{}, false
}
