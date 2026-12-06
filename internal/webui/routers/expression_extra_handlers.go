package webuiapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/bytedance/sonic"
	"github.com/go-chi/chi/v5"
	"github.com/pelletier/go-toml/v2"

	maibotcfg "MaiGo/internal/config/maibot"
	"MaiGo/internal/learners"
	botservices "MaiGo/internal/services"
)

// loadExpressionGroupsForWebUI 只读取 bot_config 的表达共享组，避免依赖完整配置校验
func loadExpressionGroupsForWebUI(instanceDir string) ([]maibotcfg.ChatStreamGroup, error) {
	instanceDir = strings.TrimSpace(instanceDir)
	if instanceDir == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(instanceDir, "config", "bot_config.toml"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var doc struct {
		Expression struct {
			ExpressionGroups []maibotcfg.ChatStreamGroup `toml:"expression_groups"`
		} `toml:"expression"`
	}
	if err := toml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("解析 bot_config.toml: %w", err)
	}
	return doc.Expression.ExpressionGroups, nil
}

// expressionVectorSettings 读取表达向量配置；未注入学习配置时回落到实例 bot_config.toml
func (d Deps) expressionVectorSettings() learners.LearningSettings {
	return learners.NormalizeLearningSettings(learners.DefaultRegistry().LearningSettings())
}

// resolveExpressionVectorIndexPath 解析表达向量索引路径，相对路径以实例根目录为准
func (d Deps) resolveExpressionVectorIndexPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	if strings.TrimSpace(d.InstanceDir) == "" {
		return filepath.Clean(raw)
	}
	return filepath.Clean(filepath.Join(d.InstanceDir, raw))
}

const expressionVectorMetaCacheMax = 4

type expressionVectorProgressEntry struct {
	Marker      string
	Dimension   int
	Fingerprint string
}

type expressionVectorClusterMemberMeta struct {
	ID         int
	Situation  string
	Style      string
	Count      int
	SessionID  string
	Checked    bool
	ModifiedBy string
}

type expressionVectorClusterMeta struct {
	EmbeddingProfileMarker string
	ClusterID              int
	Size                   int
	Members                []expressionVectorClusterMemberMeta
}

type expressionVectorExpressionMeta struct {
	ID                     int
	SessionID              string
	Situation              string
	Style                  string
	Count                  int
	Checked                bool
	ModifiedBy             string
	EmbeddingProfileMarker string
	ClusterID              int
}

type expressionVectorIndexMeta struct {
	InvalidJSON            bool
	IsNull                 bool
	GeneratedAt            string
	UpdatedAt              string
	EmbeddingModel         string
	EmbeddingDimension     int
	EmbeddingProfileMarker string
	SampleCount            int
	HasExpressions         bool
	HasItems               bool
	ExpressionCount        int
	ItemCount              int
	ClusterCount           int

	HasEmbeddingProfile bool
	EmbeddingProfile    any
	EmbeddingProfiles   any

	ProgressMarker    string
	ProgressDimension int
	IndexedByID       map[uint]expressionVectorProgressEntry

	Expressions []expressionVectorExpressionMeta
	Clusters    []expressionVectorClusterMeta
}

type expressionVectorMetaCacheEntry struct {
	size            int64
	modTimeUnixNano int64
	lastUsed        uint64
	meta            *expressionVectorIndexMeta
}

type expressionVectorMetaCacheStore struct {
	mu      sync.Mutex
	clock   uint64
	entries map[string]*expressionVectorMetaCacheEntry
}

var expressionVectorMetaCache = &expressionVectorMetaCacheStore{
	entries: make(map[string]*expressionVectorMetaCacheEntry, expressionVectorMetaCacheMax),
}

func (c *expressionVectorMetaCacheStore) get(path string, size, modTimeUnixNano int64) (*expressionVectorIndexMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[path]
	if !ok || entry.size != size || entry.modTimeUnixNano != modTimeUnixNano {
		return nil, false
	}
	c.clock++
	entry.lastUsed = c.clock
	return entry.meta, true
}

func (c *expressionVectorMetaCacheStore) put(path string, size, modTimeUnixNano int64, meta *expressionVectorIndexMeta) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clock++
	c.entries[path] = &expressionVectorMetaCacheEntry{
		size:            size,
		modTimeUnixNano: modTimeUnixNano,
		lastUsed:        c.clock,
		meta:            meta,
	}
	for len(c.entries) > expressionVectorMetaCacheMax {
		var evictKey string
		var oldest uint64
		first := true
		for key, item := range c.entries {
			if first || item.lastUsed < oldest {
				first = false
				oldest = item.lastUsed
				evictKey = key
			}
		}
		delete(c.entries, evictKey)
	}
}

func (c *expressionVectorMetaCacheStore) delete(path string) {
	if path == "" {
		return
	}
	c.mu.Lock()
	delete(c.entries, path)
	c.mu.Unlock()
}

type expressionVectorRawItem struct {
	ID                     any `json:"id"`
	SessionID              any `json:"session_id"`
	Situation              any `json:"situation"`
	Style                  any `json:"style"`
	Count                  any `json:"count"`
	Checked                any `json:"checked"`
	ModifiedBy             any `json:"modified_by"`
	Fingerprint            any `json:"fingerprint"`
	EmbeddingProfileMarker any `json:"embedding_profile_marker"`
	EmbeddingDimension     any `json:"embedding_dimension"`
	ClusterID              any `json:"cluster_id"`
}

type expressionVectorRawClusterMember struct {
	ID         any `json:"id"`
	Situation  any `json:"situation"`
	Style      any `json:"style"`
	Count      any `json:"count"`
	SessionID  any `json:"session_id"`
	Checked    any `json:"checked"`
	ModifiedBy any `json:"modified_by"`
}

type expressionVectorRawCluster struct {
	EmbeddingProfileMarker any                                `json:"embedding_profile_marker"`
	ClusterID              any                                `json:"cluster_id"`
	Size                   any                                `json:"size"`
	Members                []expressionVectorRawClusterMember `json:"members"`
}

type expressionVectorRawDoc struct {
	GeneratedAt            any             `json:"generated_at"`
	UpdatedAt              any             `json:"updated_at"`
	EmbeddingModel         any             `json:"embedding_model"`
	EmbeddingDimension     any             `json:"embedding_dimension"`
	EmbeddingProfileMarker any             `json:"embedding_profile_marker"`
	SampleCount            any             `json:"sample_count"`
	EmbeddingProfileRaw    json.RawMessage `json:"embedding_profile"`
	EmbeddingProfilesRaw   json.RawMessage `json:"embedding_profiles"`
	ExpressionsRaw         json.RawMessage `json:"expressions"`
	ItemsRaw               json.RawMessage `json:"items"`
	ClustersRaw            json.RawMessage `json:"clusters"`
}

func parseExpressionVectorIndexMeta(raw []byte) *expressionVectorIndexMeta {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return &expressionVectorIndexMeta{InvalidJSON: true, SampleCount: -1}
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return &expressionVectorIndexMeta{IsNull: true, SampleCount: -1}
	}
	if trimmed[0] != '{' {
		return &expressionVectorIndexMeta{InvalidJSON: true, SampleCount: -1}
	}
	var doc expressionVectorRawDoc
	if err := sonic.Unmarshal(trimmed, &doc); err != nil {
		return &expressionVectorIndexMeta{InvalidJSON: true, SampleCount: -1}
	}
	meta := &expressionVectorIndexMeta{
		GeneratedAt:            strings.TrimSpace(expressionAnyText(doc.GeneratedAt)),
		UpdatedAt:              strings.TrimSpace(expressionAnyText(doc.UpdatedAt)),
		EmbeddingModel:         strings.TrimSpace(expressionAnyText(doc.EmbeddingModel)),
		EmbeddingDimension:     intValue(doc.EmbeddingDimension, 0),
		EmbeddingProfileMarker: strings.TrimSpace(expressionAnyText(doc.EmbeddingProfileMarker)),
		SampleCount:            intValue(doc.SampleCount, -1),
		IndexedByID:            map[uint]expressionVectorProgressEntry{},
	}
	if len(doc.EmbeddingProfileRaw) > 0 {
		meta.HasEmbeddingProfile = true
		var decoded any
		if err := sonic.Unmarshal(doc.EmbeddingProfileRaw, &decoded); err == nil {
			meta.EmbeddingProfile = decoded
			if rawProfile, ok := decoded.(map[string]any); ok && rawProfile != nil {
				meta.ProgressMarker = strings.TrimSpace(anyTrimmed(rawProfile["marker"]))
				meta.ProgressDimension = intValue(rawProfile["dimension"], 0)
			}
		}
	}
	if len(doc.EmbeddingProfilesRaw) > 0 {
		var decoded any
		if err := sonic.Unmarshal(doc.EmbeddingProfilesRaw, &decoded); err == nil {
			meta.EmbeddingProfiles = decoded
		}
	}
	if exprRaw := bytes.TrimSpace(doc.ExpressionsRaw); len(exprRaw) > 0 && exprRaw[0] == '[' {
		var rawItems []expressionVectorRawItem
		if err := sonic.Unmarshal(exprRaw, &rawItems); err == nil {
			meta.HasExpressions = true
			meta.ExpressionCount = len(rawItems)
			meta.Expressions = make([]expressionVectorExpressionMeta, 0, len(rawItems))
			for _, item := range rawItems {
				id := intValue(item.ID, 0)
				marker := strings.TrimSpace(expressionAnyText(item.EmbeddingProfileMarker))
				meta.Expressions = append(meta.Expressions, expressionVectorExpressionMeta{
					ID:                     id,
					SessionID:              strings.TrimSpace(expressionAnyText(item.SessionID)),
					Situation:              strings.TrimSpace(expressionAnyText(item.Situation)),
					Style:                  strings.TrimSpace(expressionAnyText(item.Style)),
					Count:                  intValue(item.Count, 0),
					Checked:                boolValue(item.Checked),
					ModifiedBy:             strings.ToLower(strings.TrimSpace(expressionAnyText(item.ModifiedBy))),
					EmbeddingProfileMarker: marker,
					ClusterID:              intValue(item.ClusterID, 0),
				})
				if id > 0 {
					meta.IndexedByID[uint(id)] = expressionVectorProgressEntry{
						Marker:      strings.TrimSpace(anyTrimmed(item.EmbeddingProfileMarker)),
						Dimension:   intValue(item.EmbeddingDimension, 0),
						Fingerprint: strings.TrimSpace(anyTrimmed(item.Fingerprint)),
					}
				}
			}
		}
	}
	if itemsRaw := bytes.TrimSpace(doc.ItemsRaw); len(itemsRaw) > 0 && itemsRaw[0] == '[' {
		var rawItems []expressionVectorRawItem
		if err := sonic.Unmarshal(itemsRaw, &rawItems); err == nil {
			meta.HasItems = true
			meta.ItemCount = len(rawItems)
			for _, item := range rawItems {
				if id := intValue(item.ID, 0); id > 0 {
					meta.IndexedByID[uint(id)] = expressionVectorProgressEntry{
						Marker:      strings.TrimSpace(anyTrimmed(item.EmbeddingProfileMarker)),
						Dimension:   intValue(item.EmbeddingDimension, 0),
						Fingerprint: strings.TrimSpace(anyTrimmed(item.Fingerprint)),
					}
				}
			}
		}
	}
	if clustersRaw := bytes.TrimSpace(doc.ClustersRaw); len(clustersRaw) > 0 && clustersRaw[0] == '[' {
		var rawClusters []expressionVectorRawCluster
		if err := sonic.Unmarshal(clustersRaw, &rawClusters); err == nil {
			meta.ClusterCount = len(rawClusters)
			meta.Clusters = make([]expressionVectorClusterMeta, 0, len(rawClusters))
			for _, cluster := range rawClusters {
				members := make([]expressionVectorClusterMemberMeta, 0, len(cluster.Members))
				for _, m := range cluster.Members {
					members = append(members, expressionVectorClusterMemberMeta{
						ID:         intValue(m.ID, 0),
						Situation:  strings.TrimSpace(expressionAnyText(m.Situation)),
						Style:      strings.TrimSpace(expressionAnyText(m.Style)),
						Count:      intValue(m.Count, 0),
						SessionID:  strings.TrimSpace(expressionAnyText(m.SessionID)),
						Checked:    boolValue(m.Checked),
						ModifiedBy: strings.ToLower(strings.TrimSpace(expressionAnyText(m.ModifiedBy))),
					})
				}
				meta.Clusters = append(meta.Clusters, expressionVectorClusterMeta{
					EmbeddingProfileMarker: strings.TrimSpace(expressionAnyText(cluster.EmbeddingProfileMarker)),
					ClusterID:              intValue(cluster.ClusterID, 0),
					Size:                   intValue(cluster.Size, 0),
					Members:                members,
				})
			}
		}
	}
	return meta
}

// loadExpressionVectorMeta 按 (path, size, modTime) 缓存只含元数据的表达向量索引，跳过所有浮点向量
func (d Deps) loadExpressionVectorMeta(rawPath string) (string, *expressionVectorIndexMeta, bool, error) {
	path := d.resolveExpressionVectorIndexPath(rawPath)
	if path == "" {
		return "", nil, false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			expressionVectorMetaCache.delete(path)
			return path, nil, false, nil
		}
		return path, nil, false, err
	}
	size := info.Size()
	modNano := info.ModTime().UnixNano()
	meta, hit := expressionVectorMetaCache.get(path, size, modNano)
	if !hit {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				expressionVectorMetaCache.delete(path)
				return path, nil, false, nil
			}
			return path, nil, false, readErr
		}
		meta = parseExpressionVectorIndexMeta(raw)
		expressionVectorMetaCache.put(path, size, modNano, meta)
	}
	if meta.InvalidJSON {
		return path, nil, true, fmt.Errorf("表达向量索引格式异常: %s", path)
	}
	return path, meta, true, nil
}

func (meta *expressionVectorIndexMeta) spacePayload() map[string]any {
	if meta == nil || meta.InvalidJSON || meta.IsNull {
		return nil
	}
	payload := map[string]any{
		"embedding_profile_marker": meta.EmbeddingProfileMarker,
		"embedding_model":          meta.EmbeddingModel,
		"embedding_dimension":      meta.EmbeddingDimension,
	}
	if meta.HasEmbeddingProfile {
		payload["embedding_profile"] = meta.EmbeddingProfile
	}
	if meta.EmbeddingProfiles != nil {
		payload["embedding_profiles"] = meta.EmbeddingProfiles
	}
	profilesList, _ := meta.EmbeddingProfiles.([]any)
	if len(profilesList) == 0 {
		if meta.ExpressionCount > 0 {
			payload["expressions"] = make([]any, meta.ExpressionCount)
		} else if meta.ItemCount > 0 {
			payload["items"] = make([]any, meta.ItemCount)
		}
		if meta.ClusterCount > 0 {
			payload["clusters"] = make([]any, meta.ClusterCount)
		}
	}
	return payload
}

func (d Deps) loadExpressionVectorSpacePayloadCached(indexPath string) (map[string]any, error) {
	indexPath = strings.TrimSpace(indexPath)
	if indexPath == "" {
		return nil, nil
	}
	info, err := os.Stat(indexPath)
	if err != nil {
		if os.IsNotExist(err) {
			expressionVectorMetaCache.delete(indexPath)
			return nil, nil
		}
		return nil, err
	}
	size := info.Size()
	modNano := info.ModTime().UnixNano()
	meta, hit := expressionVectorMetaCache.get(indexPath, size, modNano)
	if !hit {
		raw, readErr := os.ReadFile(indexPath)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				expressionVectorMetaCache.delete(indexPath)
				return nil, nil
			}
			return nil, readErr
		}
		meta = parseExpressionVectorIndexMeta(raw)
		expressionVectorMetaCache.put(indexPath, size, modNano, meta)
	}
	return meta.spacePayload(), nil
}

func expressionAnyText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case bool:
		if typed {
			return "true"
		}
		return "false"
	}
	return ""
}

// expressionChatMap 拉取表达可见聊天流并建立 session_id 索引
func (d Deps) expressionChatMap(r *http.Request, store learners.WebUIStore, includeLegacy bool) map[string]learners.ChatInfo {
	out := map[string]learners.ChatInfo{}
	if store == nil {
		return out
	}
	chats, err := store.ExpressionChats(r.Context(), includeLegacy)
	if err != nil {
		return out
	}
	for _, chat := range chats {
		out[chat.SessionID] = chat
	}
	return out
}

func expressionChatInfoPayload(chat learners.ChatInfo) map[string]any {
	var expressionCount any
	if chat.ExpressionCount != nil {
		expressionCount = *chat.ExpressionCount
	}
	return map[string]any{
		"chat_id":          chat.SessionID,
		"chat_name":        chat.ChatName,
		"platform":         nullableString(chat.Platform),
		"account_id":       nullableString(chat.AccountID),
		"target_id":        nullableString(chat.TargetID),
		"is_group":         chat.IsGroup,
		"is_legacy":        chat.IsLegacy,
		"is_other_account": chat.IsOtherAccount,
		"use_expression":   chat.UseExpression,
		"enable_learning":  chat.EnableLearning,
		"expression_count": expressionCount,
	}
}

func expressionGroupTargetMatches(chat learners.ChatInfo, targetPlatform, targetItem, ruleType string) bool {
	platform := strings.TrimSpace(targetPlatform)
	item := strings.TrimSpace(targetItem)
	if platform == "" || item == "" {
		return false
	}
	if platform != "*" && platform != chat.Platform {
		return false
	}
	if item != "*" && item != chat.TargetID {
		return false
	}
	switch strings.TrimSpace(ruleType) {
	case "group":
		return chat.IsGroup
	case "private":
		return !chat.IsGroup
	}
	return platform != "*" && item != "*"
}

// expressionTargetSessionIDs 对齐 get_target_session_ids_with_wildcards：通配必须声明 group/private
func expressionTargetSessionIDs(chatByID map[string]learners.ChatInfo, target maibotcfg.TargetItem) []string {
	platform := strings.TrimSpace(target.Platform)
	item := strings.TrimSpace(target.ItemId)
	if platform == "" || item == "" {
		return nil
	}
	if platform == "*" || item == "*" {
		switch strings.TrimSpace(target.RuleType) {
		case "group", "private":
		default:
			return nil
		}
	}
	ids := make([]string, 0, len(chatByID))
	for id, chat := range chatByID {
		if expressionGroupTargetMatches(chat, platform, item, target.RuleType) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (d Deps) handleExpressionGroups(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/expression/groups"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	includeLegacy, present, boolErr := optionalQueryBool(r, "include_legacy")
	if boolErr != nil {
		writeRequestValidationError(w, *boolErr)
		return
	}
	if !present {
		includeLegacy = false
	}
	chats, err := store.ExpressionChats(r.Context(), includeLegacy)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取表达共享组失败: "+err.Error())
		return
	}
	chatByID := make(map[string]learners.ChatInfo, len(chats))
	for _, chat := range chats {
		chatByID[chat.SessionID] = chat
	}
	expressionGroups := botservices.ListSharingGroups(r.Context())
	groups := make([]map[string]any, 0)
	index := 0
	for _, group := range expressionGroups {
		if !group.Enabled || !group.Capabilities["expression"] {
			continue
		}
		isGlobal := botservices.SharingGroupIsGlobal(group)
		ids := map[string]struct{}{}
		for id := range botservices.SharingResolvedMembers(r.Context(), group) {
			if _, ok := chatByID[id]; ok {
				ids[id] = struct{}{}
			}
		}
		if isGlobal {
			for id := range chatByID {
				ids[id] = struct{}{}
			}
		}
		resolved := make([]string, 0, len(ids))
		for id := range ids {
			resolved = append(resolved, id)
		}
		sort.Strings(resolved)
		members := make([]map[string]any, 0, len(resolved))
		for _, id := range resolved {
			members = append(members, expressionChatInfoPayload(chatByID[id]))
		}
		groups = append(groups, map[string]any{
			"id":        group.ID,
			"color":     group.Color,
			"index":     index,
			"name":      group.Name,
			"chat_ids":  resolved,
			"members":   members,
			"is_global": isGlobal,
		})
		index++
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": groups})
}

func (d Deps) handleExpressionVectorBuildProgress(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	settings := d.expressionVectorSettings()
	if !settings.UseVectorExpression {
		writeJSON(w, http.StatusOK, map[string]any{"status": "disabled", "completed": 0, "total": 0, "percent": 0.0})
		return
	}
	if strings.TrimSpace(settings.ExpressionVectorIndexPath) == "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "unconfigured", "completed": 0, "total": 0, "percent": 0.0})
		return
	}
	// 未配置 embedding 模型时无法判定完成度，对齐 Python 返回 unconfigured
	currentProfile, hasProfile := learners.ExpressionVectorCurrentProfile(learners.DefaultRegistry())
	if !hasProfile || strings.TrimSpace(currentProfile.Marker) == "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "unconfigured", "completed": 0, "total": 0, "percent": 0.0})
		return
	}
	_, meta, exists, err := d.loadExpressionVectorMeta(settings.ExpressionVectorIndexPath)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取表达向量补建进度失败: "+err.Error())
		return
	}

	// 索引里的 embedding_profile 必须与当前 profile 同源，否则向量不可算作已完成
	marker := ""
	dimension := 0
	var indexedByID map[uint]expressionVectorProgressEntry
	if exists && meta != nil {
		if meta.ProgressMarker != "" && meta.ProgressMarker == strings.TrimSpace(currentProfile.Marker) {
			marker = meta.ProgressMarker
			dimension = meta.ProgressDimension
		}
		indexedByID = meta.IndexedByID
	}

	// 统计口径对齐 Python：遍历全表，跳过空 situation/style
	total := 0
	completed := 0
	store := learnerStore()
	if store != nil {
		rows, err := store.ListExpressionsForVectorProgress(r.Context())
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "获取表达向量补建进度失败: "+err.Error())
			return
		}
		for _, row := range rows {
			situation := strings.TrimSpace(row.Situation)
			style := strings.TrimSpace(row.Style)
			if row.ID == 0 || situation == "" || style == "" {
				continue
			}
			total++
			indexed, ok := indexedByID[row.ID]
			if !ok || marker == "" {
				continue
			}
			if indexed.Marker != marker {
				continue
			}
			if indexed.Dimension != dimension {
				continue
			}
			if indexed.Fingerprint != learners.ExpressionFingerprint(row.ID, situation, style) {
				continue
			}
			completed++
		}
	}

	percent := 100.0
	if total > 0 {
		percent = math.Round(float64(completed)*1000/float64(total)) / 10
	}
	status := "pending"
	switch {
	case marker == "":
		status = "waiting_profile"
	case completed >= total:
		status = "completed"
	case learners.DefaultRegistry().ExpressionVectorSyncStatus().Running:
		status = "running"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    status,
		"completed": completed,
		"total":     total,
		"percent":   percent,
	})
}

func (d Deps) handleExpressionVectorSpaces(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	settings := d.expressionVectorSettings()
	indexPath := d.resolveExpressionVectorIndexPath(settings.ExpressionVectorIndexPath)
	payload, err := d.loadExpressionVectorSpacePayloadCached(indexPath)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	registry := learners.DefaultRegistry()
	options := learners.ExpressionVectorSpacesOptions{
		Enabled: settings.UseVectorExpression,
		Sync:    registry.ExpressionVectorSyncStatus(),
	}
	if options.Enabled {
		if current, ok := learners.ExpressionVectorCurrentProfile(registry); ok {
			options.Current = &current
		}
	}
	response, err := learners.BuildExpressionVectorSpaces(payload, options)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (d Deps) handleExpressionVectorSpaceDelete(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r) {
		return
	}
	spaceID := strings.TrimSpace(chi.URLParam(r, "space_id"))
	if spaceID == "" {
		writeAPIError(w, http.StatusNotFound, "vector_space_not_found")
		return
	}
	settings := d.expressionVectorSettings()
	indexPath := d.resolveExpressionVectorIndexPath(settings.ExpressionVectorIndexPath)
	currentMarker := ""
	if settings.UseVectorExpression {
		if current, ok := learners.ExpressionVectorCurrentProfile(learners.DefaultRegistry()); ok {
			currentMarker = current.Marker
		}
	}
	status, err := learners.DeleteExpressionVectorSpaceFile(indexPath, spaceID, settings.UseVectorExpression, currentMarker)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	switch status {
	case learners.ExpressionVectorSpaceDeleted:
		expressionVectorMetaCache.delete(indexPath)
		reloadExpressionVectorStore()
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "deleted": spaceID})
	case learners.ExpressionVectorSpaceInUse:
		writeAPIError(w, http.StatusConflict, "vector_space_in_use")
	default:
		writeAPIError(w, http.StatusNotFound, "vector_space_not_found")
	}
}

// reloadExpressionVectorStore 让内存索引在删除分组后重新载入清单，避免下一次保存写回已删除分组
func reloadExpressionVectorStore() {
	store, ok := learners.DefaultRegistry().ExpressionVectors().(*learners.PersistentExpressionVectorStore)
	if !ok {
		return
	}
	_ = store.Load()
}
