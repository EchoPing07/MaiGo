package webuiapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/go-chi/chi/v5"

	memory "MaiGo/internal/common/database"
	"MaiGo/internal/learners"
	botservices "MaiGo/internal/services"

	"gorm.io/gorm"
)

func parseJargonID(w http.ResponseWriter, raw string) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value == 0 {
		writeValidationError(w, "黑话 ID 必须是非零整数")
		return 0, false
	}
	return value, true
}

func uniqueInt64IDs(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	result := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

func formatInt64IDList(ids []int64) string {
	values := make([]string, 0, len(ids))
	for _, id := range ids {
		values = append(values, fmt.Sprint(id))
	}
	return strings.Join(values, ",")
}

// 黑话列表排序与状态筛选的合法取值，对齐 Python Literal 校验
var (
	jargonSortValues   = map[string]struct{}{"time": {}, "time_asc": {}, "created": {}, "created_asc": {}, "count": {}}
	jargonStatusValues = map[string]struct{}{
		"confirmed_jargon": {}, "confirmed_not_jargon": {}, "manual_jargon": {}, "pending": {},
	}
)

func (d Deps) handleJargonList(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/list"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	page, pageSize, ok := queryPagination(w, r, 20)
	if !ok {
		return
	}
	sortBy := strings.TrimSpace(r.URL.Query().Get("sort_by"))
	if sortBy == "" {
		sortBy = "time"
	}
	if _, valid := jargonSortValues[sortBy]; !valid {
		writeAPIError(w, http.StatusBadRequest, "不支持的黑话排序: "+sortBy)
		return
	}
	query := learners.JargonWebUIQuery{
		Page:       page,
		PageSize:   pageSize,
		Search:     strings.TrimSpace(r.URL.Query().Get("search")),
		SessionID:  strings.TrimSpace(r.URL.Query().Get("session_id")),
		SessionIDs: r.URL.Query()["session_ids"],
		GroupID:    strings.TrimSpace(r.URL.Query().Get("group_id")),
		SortBy:     sortBy,
	}
	grouped, _, validationErr := optionalQueryBool(r, "grouped")
	if validationErr != nil {
		writeValidationError(w, "grouped 必须是布尔值")
		return
	}
	compact, _, validationErr := optionalQueryBool(r, "compact")
	if validationErr != nil {
		writeValidationError(w, "compact 必须是布尔值")
		return
	}
	query.Grouped = grouped
	query.Compact = compact
	if raw := strings.TrimSpace(r.URL.Query().Get("jargon_status")); raw != "" {
		if _, valid := jargonStatusValues[raw]; !valid {
			writeValidationError(w, "jargon_status 取值无效")
			return
		}
		query.JargonStatus = raw
	}
	for _, key := range []string{"is_jargon", "is_complete", "is_global"} {
		value, ok := optionalQueryBoolPtr(w, r, key)
		if !ok {
			return
		}
		switch key {
		case "is_jargon":
			query.IsJargon = value
		case "is_complete":
			query.IsComplete = value
		case "is_global":
			query.IsGlobal = value
		}
	}
	rows, total, err := store.ListJargonRows(r.Context(), query)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取黑话列表失败: "+err.Error())
		return
	}
	data := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		data = append(data, jargonRowToWebUI(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
		"data":      data,
	})
}

func (d Deps) handleJargonVersions(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/library/versions"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	if d.Memory == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "记忆管理器未初始化")
		return
	}
	content := strings.TrimSpace(r.URL.Query().Get("content"))
	if content == "" {
		writeValidationError(w, "content 为必填字段")
		return
	}
	includeHistory := true
	if value, present, err := optionalQueryBool(r, "include_history"); err != nil {
		writeValidationError(w, "include_history 必须是布尔值")
		return
	} else if present {
		includeHistory = value
	}
	views, err := store.JargonVersions(r.Context(), content, includeHistory)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "读取黑话释义失败")
		return
	}
	groups := botservices.ListSharingGroups(r.Context())
	groupNames := make(map[string]string, len(groups))
	for _, group := range groups {
		groupNames[group.ID] = group.Name
	}
	items := make([]map[string]any, 0, len(views))
	for _, view := range views {
		item := jargonRowToWebUI(view)
		switch view.ScopeKind {
		case "chat":
			item["scope_name"] = store.ChatName(r.Context(), view.ScopeID)
		case "group":
			name := groupNames[view.ScopeID]
			if name == "" {
				name = "已删除共享组"
			}
			item["scope_name"] = name
		case "global":
			item["scope_name"] = "通用词库"
		default:
			item["scope_name"] = fmt.Sprintf("旧记录 #%d", view.ID)
		}
		item["baseline_id"] = view.BaselineID
		item["last_inference_count"] = view.LastInferenceCount
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, items)
}

func parseCanonicalInt64(raw string) (int64, bool) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, strconv.FormatInt(n, 10) == raw
}

func (d Deps) handleJargonEvidence(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.Memory == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "记忆管理器未初始化")
		return
	}
	id, ok := parseJargonID(w, chi.URLParam(r, "jargon_id"))
	if !ok {
		return
	}
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeValidationError(w, "offset 必须是非负整数")
			return
		}
		offset = parsed
	}
	db := d.Memory.GetDB().WithContext(r.Context())
	linkID := id
	if sourceID, ok := learners.JargonInheritedSourceID(db, id); ok {
		linkID = sourceID
	}
	var links []learners.JargonEvidenceLink
	if err := db.Where("jargon_id = ?", linkID).Order("record_id DESC").Offset(offset).Limit(20).Find(&links).Error; err != nil {
		writeAPIError(w, http.StatusInternalServerError, "读取黑话学习证据失败")
		return
	}
	if len(links) == 0 && linkID == id {
		var baseline int64
		if err := db.Model(&learners.Jargon{}).Select("baseline_id").Where("id = ?", id).Scan(&baseline).Error; err == nil && baseline != 0 {
			_ = db.Where("jargon_id = ?", baseline).Order("record_id DESC").Limit(20).Find(&links).Error
		}
	}
	recordIDs := make([]uint, 0, len(links))
	for _, link := range links {
		recordIDs = append(recordIDs, link.RecordID)
	}
	var records []learners.JargonLearningRecord
	if len(recordIDs) > 0 {
		if err := db.Where("id IN ?", recordIDs).Find(&records).Error; err != nil {
			writeAPIError(w, http.StatusInternalServerError, "读取黑话学习记录失败")
			return
		}
	}
	byID := make(map[uint]learners.JargonLearningRecord, len(records))
	refs := make([]learners.JargonEvidenceRef, 0)
	groupsByID := make(map[uint][]learners.JargonEvidenceGroup, len(records))
	for _, record := range records {
		byID[record.ID] = record
		evidence := ""
		if record.Evidence != nil {
			evidence = *record.Evidence
		}
		groups := learners.ParseJargonEvidenceGroups(evidence)
		groupsByID[record.ID] = groups
		for _, group := range groups {
			refs = append(refs, group...)
		}
	}
	messageRows := make(map[string][]memory.MessageLog)
	keys := make([]string, 0)
	seen := make(map[string]struct{})
	for _, ref := range refs {
		key := ref.Platform + "\x00" + ref.MessageID
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			keys = append(keys, key)
		}
	}
	if len(keys) > 400 {
		keys = keys[:400]
	}
	byPlatform := make(map[string][]string)
	for _, key := range keys {
		platform, messageID, _ := strings.Cut(key, "\x00")
		byPlatform[platform] = append(byPlatform[platform], messageID)
	}
	const chunkSize = 500
	for platform, msgIDs := range byPlatform {
		for start := 0; start < len(msgIDs); start += chunkSize {
			end := start + chunkSize
			if end > len(msgIDs) {
				end = len(msgIDs)
			}
			chunk := msgIDs[start:end]
			numericIDs := make([]int64, 0, len(chunk))
			chunkWanted := make(map[string]struct{}, len(chunk))
			for _, id := range chunk {
				chunkWanted[id] = struct{}{}
				if parsed, ok := parseCanonicalInt64(id); ok {
					numericIDs = append(numericIDs, parsed)
				}
			}
			query := db.Model(&memory.MessageLog{}).
				Select("id, message_id, external_message_id, session_id, processed_plain_text, user_cardname, user_nickname, timestamp").
				Where("platform = ?", platform)
			if len(numericIDs) > 0 {
				query = query.Where("message_id IN ? OR external_message_id IN ?", numericIDs, chunk)
			} else {
				query = query.Where("external_message_id IN ?", chunk)
			}
			var matches []memory.MessageLog
			if err := query.Find(&matches).Error; err != nil {
				continue
			}
			for _, row := range matches {
				numKey := strconv.FormatInt(row.MessageID, 10)
				if _, ok := chunkWanted[numKey]; ok {
					k := platform + "\x00" + numKey
					messageRows[k] = append(messageRows[k], row)
				}
				extKey := row.ExternalMessageID
				if extKey != numKey {
					if _, ok := chunkWanted[extKey]; ok {
						k := platform + "\x00" + extKey
						messageRows[k] = append(messageRows[k], row)
					}
				}
			}
		}
	}
	output := make([]map[string]any, 0, len(records))
	for _, link := range links {
		record, ok := byID[link.RecordID]
		if !ok {
			continue
		}
		passages := make([][]map[string]any, 0)
		unavailable := 0
		for _, group := range groupsByID[record.ID] {
			passage := make([]map[string]any, 0)
			for _, ref := range group {
				matches := messageRows[ref.Platform+"\x00"+ref.MessageID]
				if record.SessionID != nil {
					filtered := make([]memory.MessageLog, 0, len(matches))
					for _, message := range matches {
						if message.SessionID == *record.SessionID {
							filtered = append(filtered, message)
						}
					}
					matches = filtered
				}
				if len(matches) != 1 {
					unavailable++
					continue
				}
				message := matches[0]
				text := learners.ExtractLearningText([]string{message.ProcessedPlainText})
				if text == "" {
					unavailable++
					continue
				}
				sender := message.UserCardname
				if strings.TrimSpace(sender) == "" {
					sender = message.UserNickname
				}
				passage = append(passage, map[string]any{"sender": sender, "time": message.Timestamp, "text": text})
			}
			if len(passage) > 0 {
				passages = append(passages, passage)
			}
		}
		sourceName := "旧记录（来源未确定）"
		if record.ScopeKind == "import" {
			sourceName = "导入文段"
		} else if record.SessionID != nil && *record.SessionID != "" {
			if name := learners.DefaultRegistry().LearningSessionDisplayName(r.Context(), *record.SessionID); name != "" {
				sourceName = name
			}
		}
		output = append(output, map[string]any{
			"id": record.ID, "content": record.Content, "session_id": record.SessionID,
			"scope_kind": record.ScopeKind, "scope_id": record.ScopeID, "evidence": record.Evidence,
			"excerpt": record.Excerpt, "recorded_at": record.RecordedAt, "passages": passages,
			"unavailable": unavailable, "source_name": sourceName,
		})
	}
	writeJSON(w, http.StatusOK, output)
}

type jargonScopeChangeRequest struct {
	Action   string         `json:"action"`
	Kind     string         `json:"kind"`
	Target   string         `json:"target"`
	Versions map[string]int `json:"versions"`
	Inherit  int64          `json:"inherit_id"`
}

func (d Deps) handleJargonScopeChange(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	if d.Memory == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "记忆管理器未初始化")
		return
	}
	var request jargonScopeChangeRequest
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&request); err != nil {
		writeValidationError(w, "请求格式错误")
		return
	}
	request.Target = strings.TrimSpace(request.Target)
	if request.Action != "move" && request.Action != "merge" && request.Action != "split" {
		writeValidationError(w, "action 取值无效")
		return
	}
	if request.Kind != "chat" && request.Kind != "group" && request.Kind != "global" {
		writeValidationError(w, "kind 取值无效")
		return
	}
	if request.Kind == "global" && request.Target != "" {
		writeValidationError(w, "通用词条无需 target")
		return
	}
	store, ok := d.requireLearnerStore(w, "/api/webui/jargon/library/scope", "记忆管理器未初始化")
	if !ok {
		return
	}
	if request.Kind == "chat" {
		if !store.ExistingSession(r.Context(), request.Target) {
			writeAPIError(w, http.StatusBadRequest, "目标聊天流不存在")
			return
		}
		if groups, err := botservices.ResolveSharingGroupIDs(request.Target, "jargon"); err == nil && len(groups) > 0 {
			writeAPIError(w, http.StatusConflict, "该聊天已加入黑话共享组，请选择共享组作为目标作用域")
			return
		}
	}
	if request.Kind == "group" {
		found := false
		for _, group := range botservices.ListSharingGroups(r.Context()) {
			if group.ID == request.Target && group.Enabled && group.Capabilities["jargon"] {
				found = true
				break
			}
		}
		if !found {
			writeAPIError(w, http.StatusConflict, "请选择启用黑话的共享组")
			return
		}
	}
	if len(request.Versions) == 0 || request.Inherit == 0 {
		writeValidationError(w, "versions 与 inherit_id 为必填字段")
		return
	}
	ids := make([]int64, 0, len(request.Versions))
	revisions := make(map[int64]int, len(request.Versions))
	for rawID, revision := range request.Versions {
		id, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || id == 0 {
			writeValidationError(w, "versions 键必须是有效的黑话 ID")
			return
		}
		ids = append(ids, id)
		revisions[id] = revision
	}
	var created int64
	err := d.Memory.GetDB().WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		if err := learners.MaterializeJargonIDsTx(tx, ids); err != nil {
			return err
		}
		if request.Kind == "chat" {
			if err := learners.MaterializeJargonScopeTx(tx, "chat", request.Target); err != nil {
				return err
			}
		}
		var sources []learners.Jargon
		if err := tx.Where("id IN ? AND scope_kind <> ?", ids, "snapshot").Find(&sources).Error; err != nil {
			return err
		}
		if len(sources) != len(ids) {
			return fmt.Errorf("释义已变化，请刷新后重新选择")
		}
		var selected *learners.Jargon
		term := ""
		for i := range sources {
			source := &sources[i]
			if source.IsGlobal {
				return fmt.Errorf("通用词条不能移动、复制或参与作用域合并")
			}
			if source.Revision != revisions[source.ID] {
				return fmt.Errorf("释义已变化，请刷新后重新选择")
			}
			if term == "" {
				term = strings.ToLower(strings.TrimSpace(source.Content))
			} else if term != strings.ToLower(strings.TrimSpace(source.Content)) {
				return fmt.Errorf("只能合并同名词条")
			}
			if source.ID == request.Inherit {
				selected = source
			}
			if source.Archived && request.Action != "split" {
				return fmt.Errorf("历史版本只能复制到新的作用域")
			}
		}
		if selected == nil {
			return fmt.Errorf("inherit_id 未包含在 versions 中")
		}
		if request.Kind == "global" && (request.Action != "move" || len(sources) != 1) {
			return fmt.Errorf("请选择一个普通词条转为通用词条")
		}
		if request.Action != "merge" && len(sources) != 1 {
			return fmt.Errorf("请选择一个来源")
		}
		var target learners.Jargon
		targetErr := tx.Where("lower(trim(content)) = ? AND scope_kind = ? AND scope_id = ? AND archived = ?", term, request.Kind, request.Target, false).First(&target).Error
		targetExists := targetErr == nil
		if targetErr != nil && !errors.Is(targetErr, gorm.ErrRecordNotFound) {
			return targetErr
		}
		_, targetInVersions := revisions[target.ID]
		if targetExists && (request.Action != "merge" || !targetInVersions) {
			return fmt.Errorf("目标已存在同名释义，请在合并中选择继承版本")
		}
		if targetExists {
			included := false
			for _, source := range sources {
				if source.ID == target.ID {
					included = true
				}
			}
			if !included {
				return fmt.Errorf("目标释义未包含在 revisions 中")
			}
		}
		if request.Action != "split" {
			for _, source := range sources {
				if err := tx.Model(&learners.Jargon{}).Where("id = ?", source.ID).Updates(map[string]any{"archived": true, "revision": gorm.Expr("revision + 1")}).Error; err != nil {
					return err
				}
			}
		}
		counts, err := encodeJargonScopeCounts(selected.SessionIDDict, request.Kind, request.Target)
		if err != nil {
			return err
		}
		clone := learners.Jargon{
			Content: selected.Content, Meaning: selected.Meaning, SessionIDDict: counts, Count: selected.Count,
			IsJargon: selected.IsJargon, IsComplete: selected.IsComplete, IsGlobal: request.Kind == "global",
			LastInferenceCount: selected.LastInferenceCount, CreatedBy: selected.CreatedBy,
			CreatedTimestamp: selected.CreatedTimestamp, UpdatedTimestamp: time.Now(), ScopeKind: request.Kind,
			ScopeID: request.Target, BaselineID: selected.BaselineID, AllowUpdate: selected.AllowUpdate,
		}
		if clone.BaselineID == nil {
			baseline := selected.ID
			clone.BaselineID = &baseline
		}
		if request.Kind == "global" {
			clone.AllowUpdate = true
			clone.IsComplete = false
		}
		if request.Kind == "group" {
			chats := []string{}
			for _, source := range sources {
				if source.ScopeKind == "chat" {
					chats = append(chats, source.ScopeID)
				}
				if source.ScopeKind == "group" && source.ScopeID == request.Target {
					chats = append(chats, learners.ParseJargonContributingChats(source.ContributingChats)...)
				}
			}
			clone.ContributingChats = learners.EncodeJargonContributingChats(chats)
		}
		if err := tx.Create(&clone).Error; err != nil {
			return err
		}
		for _, source := range sources {
			if err := tx.Exec("INSERT INTO jargon_evidence_links(jargon_id,record_id) SELECT ?,record_id FROM jargon_evidence_links WHERE jargon_id = ? ON CONFLICT(jargon_id,record_id) DO NOTHING", clone.ID, source.ID).Error; err != nil {
				return err
			}
		}
		created = clone.ID
		return nil
	})
	if err != nil {
		if strings.Contains(err.Error(), "释义已变化") || strings.Contains(err.Error(), "目标已存在") {
			writeAPIError(w, http.StatusConflict, err.Error())
			return
		}
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": created})
}

func encodeJargonScopeCounts(raw, kind, target string) (string, error) {
	var counts map[string]int
	if err := json.Unmarshal([]byte(raw), &counts); err != nil || counts == nil {
		counts = map[string]int{}
	}
	if kind == "chat" {
		count := counts[target]
		if count < 1 {
			count = 1
		}
		counts = map[string]int{target: count}
	}
	encoded, err := json.Marshal(counts)
	return string(encoded), err
}

// jargonTimestampJSON 对齐 Python 列表/详情：空时间返回 "" 而非零值时间戳
func jargonTimestampJSON(t time.Time) any {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func jargonRowToWebUI(row learners.JargonWebUIRow) map[string]any {
	sessionID := ""
	if len(row.SessionIDs) > 0 {
		sessionID = row.SessionIDs[0]
	}
	var chatName any
	if row.ChatName != "" {
		chatName = row.ChatName
	}
	sessionIDs := row.SessionIDs
	if sessionIDs == nil {
		sessionIDs = []string{}
	}
	chatNames := row.ChatNames
	if chatNames == nil {
		chatNames = []string{}
	}
	result := map[string]any{
		"id":                      row.ID,
		"content":                 row.Content,
		"meaning":                 row.Meaning,
		"session_id":              sessionID,
		"session_ids":             sessionIDs,
		"chat_name":               chatName,
		"chat_names":              chatNames,
		"count":                   row.Count,
		"is_jargon":               row.IsJargon,
		"is_legacy_empty_meaning": row.IsLegacyEmptyMeaning,
		"is_complete":             row.IsComplete,
		"is_global":               row.IsGlobal,
		"scope_kind":              row.ScopeKind,
		"scope_id":                row.ScopeID,
		"scope_name":              row.ScopeName,
		"baseline_id":             row.BaselineID,
		"archived":                row.Archived,
		"revision":                row.Revision,
		"last_inference_count":    row.LastInferenceCount,
		"allow_update":            row.AllowUpdate,
		"contributing_chats":      row.ContributingChats,
		"jargon_status":           row.JargonStatus,
		"scope_ids":               row.ScopeIDs,
		"meaning_count":           row.MeaningCount,
		"created_by":              string(row.CreatedBy),
		"created_timestamp":       jargonTimestampJSON(row.CreatedTimestamp),
		"updated_timestamp":       jargonTimestampJSON(row.UpdatedTimestamp),
	}
	if len(row.ScopeVersions) > 0 {
		versions := make([]map[string]any, 0, len(row.ScopeVersions))
		for _, version := range row.ScopeVersions {
			versions = append(versions, jargonRowToWebUI(version))
		}
		result["scope_versions"] = versions
	}
	return result
}

func (d Deps) handleJargonChats(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/chats"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	includeEmpty, present, boolErr := optionalQueryBool(r, "include_empty")
	if boolErr != nil {
		writeRequestValidationError(w, *boolErr)
		return
	}
	if !present {
		includeEmpty = false
	}
	chats, err := store.JargonChats(r.Context(), includeEmpty)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取聊天列表失败: "+err.Error())
		return
	}
	data := make([]map[string]any, 0, len(chats))
	for _, chat := range chats {
		data = append(data, jargonChatToWebUI(chat))
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": data})
}

func jargonChatToWebUI(chat learners.JargonChat) map[string]any {
	return map[string]any{
		"session_id":   chat.SessionID,
		"chat_name":    chat.ChatName,
		"platform":     nullableString(chat.Platform),
		"account_id":   nullableString(chat.AccountID),
		"target_id":    nullableString(chat.TargetID),
		"is_group":     chat.IsGroup,
		"jargon_count": chat.JargonCount,
	}
}

func (d Deps) handleJargonStats(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/stats/summary"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	stats, err := store.JargonStats(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取黑话统计失败: "+err.Error())
		return
	}
	topChats := stats.TopChats
	if topChats == nil {
		topChats = map[string]int{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data": map[string]any{
			"total":                stats.Total,
			"confirmed_jargon":     stats.ConfirmedJargon,
			"confirmed_not_jargon": stats.ConfirmedNotJargon,
			"pending":              stats.Pending,
			"manual_jargon":        stats.ManualJargon,
			"global_count":         stats.GlobalCount,
			"complete_count":       stats.CompleteCount,
			"chat_count":           stats.ChatCount,
			"top_chats":            topChats,
		},
	})
}

type jargonExportRequestBody struct {
	GroupID         string   `json:"group_id"`
	IDs             []int64  `json:"ids"`
	SessionIDs      []string `json:"session_ids"`
	IncludeChatInfo bool     `json:"include_chat_info"`
	idsPresent      bool
	sessionPresent  bool
	groupPresent    bool
}

func (d Deps) handleJargonExport(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/export"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	raw, ok := readJSONBody(w, r)
	if !ok {
		return
	}
	var req jargonExportRequestBody
	if len(raw) > 0 {
		if err := sonic.ConfigDefault.Unmarshal(raw, &req); err != nil {
			writeValidationError(w, "请求格式错误")
			return
		}
	}
	req.idsPresent = bodyHasKey(raw, "ids")
	req.sessionPresent = bodyHasKey(raw, "session_ids")
	req.groupPresent = bodyHasKey(raw, "group_id") && strings.TrimSpace(req.GroupID) != ""
	query := learners.JargonExportQuery{
		IDs:             req.IDs,
		HasIDs:          req.idsPresent,
		GroupID:         strings.TrimSpace(req.GroupID),
		HasGroupID:      req.groupPresent,
		SessionIDs:      req.SessionIDs,
		HasSessionIDs:   req.sessionPresent,
		IncludeChatInfo: req.IncludeChatInfo,
	}
	rows, err := store.ExportJargons(r.Context(), query)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "导出黑话失败: "+err.Error())
		return
	}
	if query.HasIDs {
		unique := uniqueInt64IDs(query.IDs)
		if len(rows) != len(unique) {
			missing, err := store.MissingJargonIDs(r.Context(), query)
			if err != nil {
				writeAPIError(w, http.StatusInternalServerError, "导出黑话失败: "+err.Error())
				return
			}
			writeAPIError(w, http.StatusBadRequest, "部分黑话不存在: "+formatInt64IDList(missing))
			return
		}
	}
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		item := map[string]any{
			"group_name":   row.GroupName,
			"content":      row.Content,
			"meaning":      row.Meaning,
			"count":        row.Count,
			"is_jargon":    row.IsJargon,
			"is_complete":  row.IsComplete,
			"is_global":    row.IsGlobal,
			"created_by":   string(row.CreatedBy),
			"scope_kind":   row.ScopeKind,
			"allow_update": row.AllowUpdate,
			"targets":      nil,
		}
		if query.IncludeChatInfo {
			targets := make([]map[string]any, 0, len(row.Targets))
			for _, target := range row.Targets {
				targets = append(targets, map[string]any{
					"platform":   target.Platform,
					"id":         target.ID,
					"type":       target.Type,
					"account_id": nullableString(target.AccountID),
					"scope":      nullableString(target.Scope),
					"count":      target.Count,
				})
			}
			item["targets"] = targets
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":           true,
		"version":           2,
		"type":              "maibot.jargon.export",
		"exported_at":       time.Now().Format(time.RFC3339),
		"include_chat_info": query.IncludeChatInfo,
		"count":             len(items),
		"jargons":           items,
	})
}

type jargonConflictPayload struct {
	GroupName  *string  `json:"group_name"`
	ID         int64    `json:"id"`
	Meaning    string   `json:"meaning"`
	IsGlobal   bool     `json:"is_global"`
	SessionIDs []string `json:"session_ids"`
}

type jargonImportItem struct {
	Content     *string `json:"content"`
	Meaning     string  `json:"meaning"`
	Count       int     `json:"count"`
	IsJargon    *bool   `json:"is_jargon"`
	IsComplete  bool    `json:"is_complete"`
	IsGlobal    bool    `json:"is_global"`
	AllowUpdate *bool   `json:"allow_update"`
	Excerpt     string  `json:"excerpt"`
}

type jargonImportBody struct {
	TargetSessionIDs []string                           `json:"target_session_ids"`
	IsGlobal         bool                               `json:"is_global"`
	ConflictStrategy string                             `json:"conflict_strategy"`
	Replacements     map[string][]jargonConflictPayload `json:"replacements"`
	Merges           map[string][]jargonConflictPayload `json:"merges"`
	ReviewedSkips    []string                           `json:"reviewed_skips"`
	Jargons          *[]jargonImportItem                `json:"jargons"`
}

func convertJargonConflicts(source map[string][]jargonConflictPayload) map[string][]learners.JargonConflictRecord {
	if source == nil {
		return nil
	}
	result := make(map[string][]learners.JargonConflictRecord, len(source))
	for content, records := range source {
		converted := make([]learners.JargonConflictRecord, 0, len(records))
		for _, record := range records {
			converted = append(converted, learners.JargonConflictRecord{
				GroupName: record.GroupName, ID: record.ID, Meaning: record.Meaning,
				IsGlobal: record.IsGlobal, SessionIDs: record.SessionIDs,
			})
		}
		result[content] = converted
	}
	return result
}

func (d Deps) parseJargonImportRequest(w http.ResponseWriter, r *http.Request, store learners.WebUIStore) (learners.JargonImportInput, bool) {
	var body jargonImportBody
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&body); err != nil {
		writeValidationError(w, "请求格式错误")
		return learners.JargonImportInput{}, false
	}
	if body.ConflictStrategy == "" {
		body.ConflictStrategy = "skip"
	}
	if body.ConflictStrategy != "skip" && body.ConflictStrategy != "overwrite" {
		writeValidationError(w, "conflict_strategy 仅支持 skip 或 overwrite")
		return learners.JargonImportInput{}, false
	}
	if body.IsGlobal && len(body.TargetSessionIDs) > 0 {
		writeAPIError(w, http.StatusBadRequest, "全局导入不能同时指定聊天")
		return learners.JargonImportInput{}, false
	}
	var targets []string
	if !body.IsGlobal {
		normalized, ok := requireExistingSessionIDs(store, w, r, body.TargetSessionIDs)
		if !ok {
			return learners.JargonImportInput{}, false
		}
		targets = normalized
	}
	if body.Jargons == nil {
		writeValidationError(w, "jargons 为必填字段")
		return learners.JargonImportInput{}, false
	}
	if len(*body.Jargons) == 0 {
		writeAPIError(w, http.StatusBadRequest, "导入文件中没有黑话")
		return learners.JargonImportInput{}, false
	}
	items := make([]learners.JargonImportItem, 0, len(*body.Jargons))
	for _, item := range *body.Jargons {
		if item.Content == nil {
			writeValidationError(w, "jargons.content 为必填字段")
			return learners.JargonImportInput{}, false
		}
		items = append(items, learners.JargonImportItem{
			Content: *item.Content, Meaning: item.Meaning, Count: item.Count,
			IsJargon: item.IsJargon, IsComplete: item.IsComplete, IsGlobal: item.IsGlobal,
			AllowUpdate: item.AllowUpdate, Excerpt: item.Excerpt,
		})
	}
	skips := make(map[string]struct{}, len(body.ReviewedSkips))
	for _, content := range body.ReviewedSkips {
		skips[content] = struct{}{}
	}
	return learners.JargonImportInput{
		TargetSessionIDs: targets,
		IsGlobal:         body.IsGlobal,
		Items:            items,
		ConflictStrategy: body.ConflictStrategy,
		Replacements:     convertJargonConflicts(body.Replacements),
		Merges:           convertJargonConflicts(body.Merges),
		ReviewedSkips:    skips,
		Reviewed:         body.Replacements != nil || len(body.Merges) > 0,
	}, true
}

func (d Deps) handleJargonImportPreview(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/import/preview"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	input, ok := d.parseJargonImportRequest(w, r, store)
	if !ok {
		return
	}
	conflicts, err := store.PreviewJargonImport(r.Context(), input)
	if err != nil {
		if errors.Is(err, learners.ErrJargonImportConflict) {
			writeAPIError(w, http.StatusConflict, err.Error())
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "预览黑话导入失败: "+err.Error())
		return
	}
	output := make([]map[string]any, 0, len(conflicts))
	for _, conflict := range conflicts {
		records := make([]map[string]any, 0, len(conflict.Records))
		for _, record := range conflict.Records {
			sessionIDs := record.SessionIDs
			if sessionIDs == nil {
				sessionIDs = []string{}
			}
			records = append(records, map[string]any{
				"group_name": record.GroupName, "id": record.ID, "meaning": record.Meaning,
				"is_global": record.IsGlobal, "session_ids": sessionIDs,
			})
		}
		output = append(output, map[string]any{"content": conflict.Content, "records": records})
	}
	writeJSON(w, http.StatusOK, output)
}

func (d Deps) handleJargonImport(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/import"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	input, ok := d.parseJargonImportRequest(w, r, store)
	if !ok {
		return
	}
	result, err := store.ImportJargons(r.Context(), input)
	if err != nil {
		if errors.Is(err, learners.ErrJargonImportConflict) || errors.Is(err, learners.ErrJargonImportStale) {
			writeAPIError(w, http.StatusConflict, err.Error())
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "导入黑话失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":        true,
		"message":        fmt.Sprintf("导入完成：成功 %d 个，跳过 %d 个，失败 %d 个", result.Imported, result.Skipped, result.Failed),
		"imported_count": result.Imported,
		"skipped_count":  result.Skipped,
		"failed_count":   result.Failed,
	})
}

func (d Deps) handleJargonOverview(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/stats/overview"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	overview, err := store.JargonOverview(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取黑话总览失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

func (d Deps) handleJargonDetail(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/{jargon_id}"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	id, ok := parseJargonID(w, chi.URLParam(r, "jargon_id"))
	if !ok {
		return
	}
	row, err := store.GetJargonRow(r.Context(), id)
	if err != nil {
		if errors.Is(err, learners.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "黑话不存在")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "获取黑话详情失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": jargonRowToWebUI(*row)})
}

type jargonCreateBody struct {
	GroupID    string   `json:"group_id"`
	Content    *string  `json:"content"`
	Meaning    *string  `json:"meaning"`
	SessionID  *string  `json:"session_id"`
	SessionIDs []string `json:"session_ids"`
	IsGlobal   bool     `json:"is_global"`
}

func (d Deps) handleJargonCreate(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	var body jargonCreateBody
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&body); err != nil {
		writeValidationError(w, "请求格式错误")
		return
	}
	if body.Content == nil {
		writeValidationError(w, "content 为必填字段")
		return
	}
	content := strings.TrimSpace(*body.Content)
	if content == "" {
		writeAPIError(w, http.StatusBadRequest, "黑话内容不能为空")
		return
	}
	meaning := ""
	if body.Meaning != nil {
		meaning = strings.TrimSpace(*body.Meaning)
	}
	rawSessionIDs := body.SessionIDs
	if body.SessionIDs == nil && body.SessionID != nil && strings.TrimSpace(*body.SessionID) != "" {
		rawSessionIDs = []string{*body.SessionID}
	}
	var sessionIDs []string
	if len(rawSessionIDs) > 0 || !body.IsGlobal {
		normalized, ok := requireExistingSessionIDs(store, w, r, rawSessionIDs)
		if !ok {
			return
		}
		sessionIDs = normalized
	}
	row, err := store.CreateJargonRow(r.Context(), learners.JargonCreateInput{
		GroupID:    strings.TrimSpace(body.GroupID),
		Content:    content,
		Meaning:    meaning,
		SessionIDs: sessionIDs,
		IsGlobal:   body.IsGlobal,
	})
	if err != nil {
		switch {
		case errors.Is(err, learners.ErrJargonConflict):
			writeAPIError(w, http.StatusBadRequest, "该范围中已存在相同内容的手动黑话")
		case errors.Is(err, learners.ErrJargonContentEmpty):
			writeAPIError(w, http.StatusBadRequest, "黑话内容不能为空")
		default:
			writeAPIError(w, http.StatusInternalServerError, "创建黑话失败: "+err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "创建成功",
		"data":    jargonRowToWebUI(*row),
	})
}

type jargonUpdateBody struct {
	Content           *string        `json:"content"`
	Meaning           *string        `json:"meaning"`
	SessionID         *string        `json:"session_id"`
	SessionIDs        []string       `json:"session_ids"`
	IsGlobal          *bool          `json:"is_global"`
	IsJargon          *bool          `json:"is_jargon"`
	CreatedBy         *string        `json:"created_by"`
	AllowUpdate       *bool          `json:"allow_update"`
	Revision          *int           `json:"revision"`
	AllScopeRevisions map[string]int `json:"all_scope_revisions"`
}

func (d Deps) handleJargonUpdate(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/{jargon_id}"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	id, ok := parseJargonID(w, chi.URLParam(r, "jargon_id"))
	if !ok {
		return
	}
	raw, ok := readJSONBody(w, r)
	if !ok {
		return
	}
	if len(raw) == 0 {
		writeValidationError(w, "请求格式错误")
		return
	}
	var body jargonUpdateBody
	if err := sonic.ConfigDefault.Unmarshal(raw, &body); err != nil {
		writeValidationError(w, "请求格式错误")
		return
	}
	update := learners.JargonUpdateInput{
		Content:           body.Content,
		Meaning:           body.Meaning,
		HasMeaning:        bodyHasKey(raw, "meaning"),
		IsGlobal:          body.IsGlobal,
		IsJargon:          body.IsJargon,
		HasIsJargon:       bodyHasKey(raw, "is_jargon"),
		AllowUpdate:       body.AllowUpdate,
		ExpectedRevision:  body.Revision,
		AllScopeRevisions: make(map[int64]int, len(body.AllScopeRevisions)),
	}
	for rawID, revision := range body.AllScopeRevisions {
		parsed, err := strconv.ParseInt(rawID, 10, 64)
		if err != nil || parsed == 0 {
			writeValidationError(w, "all_scope_revisions 键必须是有效的黑话 ID")
			return
		}
		update.AllScopeRevisions[parsed] = revision
	}
	if len(update.AllScopeRevisions) == 0 {
		update.AllScopeRevisions = nil
	} else if body.Content != nil || body.SessionIDs != nil || body.SessionID != nil || body.IsGlobal != nil || body.CreatedBy != nil {
		writeValidationError(w, "保存到全部仅支持修改含义、状态和更新开关")
		return
	}
	if body.SessionIDs != nil {
		normalized, ok := requireExistingSessionIDs(store, w, r, body.SessionIDs)
		if !ok {
			return
		}
		update.SessionIDs = normalized
		update.HasSessionIDs = true
	} else if body.SessionID != nil && strings.TrimSpace(*body.SessionID) != "" {
		normalized, ok := requireExistingSessionIDs(store, w, r, []string{*body.SessionID})
		if !ok {
			return
		}
		update.SessionID = &normalized[0]
		update.HasSessionID = true
	}
	if body.CreatedBy != nil {
		createdBy := learners.JargonCreatedBy(strings.ToUpper(strings.TrimSpace(*body.CreatedBy)))
		if createdBy != learners.JargonCreatedByManual && createdBy != learners.JargonCreatedByAI {
			writeValidationError(w, "created_by 仅支持 AI 或 MANUAL")
			return
		}
		update.CreatedBy = &createdBy
	}
	row, err := store.UpdateJargonRow(r.Context(), id, update)
	if err != nil {
		switch {
		case errors.Is(err, learners.ErrNotFound):
			writeAPIError(w, http.StatusNotFound, "黑话不存在")
		case errors.Is(err, learners.ErrJargonContentEmpty):
			writeAPIError(w, http.StatusBadRequest, "黑话内容不能为空")
		case errors.Is(err, learners.ErrJargonRevisionConflict):
			writeAPIError(w, http.StatusConflict, err.Error())
		case errors.Is(err, learners.ErrJargonScopeChangeRequired):
			writeAPIError(w, http.StatusConflict, err.Error())
		case errors.Is(err, learners.ErrJargonContentImmutable):
			writeAPIError(w, http.StatusConflict, err.Error())
		default:
			writeAPIError(w, http.StatusInternalServerError, "更新黑话失败: "+err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "更新成功",
		"data":    jargonRowToWebUI(*row),
	})
}

func (d Deps) handleJargonDelete(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/{jargon_id}"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	id, ok := parseJargonID(w, chi.URLParam(r, "jargon_id"))
	if !ok {
		return
	}
	if _, err := store.GetJargonRow(r.Context(), id); err != nil {
		if errors.Is(err, learners.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "黑话不存在")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "删除黑话失败: "+err.Error())
		return
	}
	deleted, err := store.DeleteJargonRows(r.Context(), []int64{id})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "删除黑话失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"message":       "删除成功",
		"deleted_count": deleted,
	})
}

func (d Deps) handleJargonBatchDelete(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/batch/delete"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	var body struct {
		IDs *[]int64 `json:"ids"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&body); err != nil {
		writeValidationError(w, "请求格式错误")
		return
	}
	if body.IDs == nil {
		writeValidationError(w, "ids 为必填字段")
		return
	}
	if len(*body.IDs) == 0 {
		writeAPIError(w, http.StatusBadRequest, "ID列表不能为空")
		return
	}
	deleted, err := store.DeleteJargonRows(r.Context(), *body.IDs)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "批量删除黑话失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"message":       fmt.Sprintf("成功删除 %d 条黑话", deleted),
		"deleted_count": deleted,
	})
}

func (d Deps) handleJargonBatchSetJargon(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/batch/set-jargon"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	rawIDs, present := r.URL.Query()["ids"]
	if !present {
		writeValidationError(w, "ids 为必填字段")
		return
	}
	if len(rawIDs) == 0 {
		writeAPIError(w, http.StatusBadRequest, "ID列表不能为空")
		return
	}
	ids := make([]int64, 0, len(rawIDs))
	for _, raw := range rawIDs {
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || value == 0 {
			writeValidationError(w, "ids 必须是非零整数")
			return
		}
		ids = append(ids, value)
	}
	isJargon, present, boolErr := optionalQueryBool(r, "is_jargon")
	if boolErr != nil {
		writeRequestValidationError(w, *boolErr)
		return
	}
	if !present {
		writeValidationError(w, "缺少或无效的 is_jargon 参数")
		return
	}
	updated, err := store.SetJargonStatus(r.Context(), ids, isJargon)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "批量更新黑话状态失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": fmt.Sprintf("成功更新 %d 条黑话状态", updated),
		"data":    nil,
	})
}

// requireExistingSessionIDs 校验并去重聊天流 ID，顺序保持不变
