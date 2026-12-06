package emojisystem

// 表情语义索引，对齐 src/emoji_system/semantic_match.py
//
// 标签与向量存放在实例目录的 data/emoji_semantic_index.sqlite3。
// 注册后异步排队索引；定时维护每轮补一小批，失败条目下轮轮转重试。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"MaiGo/internal/common/llmjson"
	"MaiGo/internal/llm_models"

	"MaiGo/internal/common/database/sqlite"
	"go.uber.org/zap"
)

const (
	emojiSemanticIndexRelativePath = "data/emoji_semantic_index.sqlite3"
	emojiSemanticBackfillBatch     = 4
	emojiSemanticMaxDBs            = 4
	emojiSemanticMaxAxisLabels     = 8
	emojiSemanticMaxVectorMatrices = 4
	emojiSemanticMaxVectorBytes    = 64 << 20
)

var (
	emojiSemanticIndexPathOverride string
	emojiSemanticIndexLock         sync.Mutex
	emojiSemanticTagLock           sync.Mutex
	emojiSemanticPending           = map[string]struct{}{}
	emojiSemanticPendingMu         sync.Mutex
	emojiSemanticBackfillCursor    int
	emojiSemanticBackfillMu        sync.Mutex

	emojiSemanticStoresMu sync.Mutex
	emojiSemanticStores   = map[string]*emojiSemanticStore{}
	emojiSemanticStoreUse = map[string]uint64{}
	emojiSemanticStoreSeq uint64
)

// EmojiTags 表情包的情绪标签与画面标签
type EmojiTags struct {
	EmotionTags []string `json:"emotion_tags"`
	ContentTags []string `json:"content_tags"`
}

func (t EmojiTags) embeddingTexts() map[string]string {
	texts := map[string]string{}
	if len(t.ContentTags) > 0 {
		texts["content"] = strings.Join(t.ContentTags, "、")
	}
	if len(t.EmotionTags) > 0 {
		texts["emotion"] = strings.Join(t.EmotionTags, "、")
	}
	return texts
}

func normalizeEmojiTags(tags []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out
}

func validateEmojiTags(raw string) (EmojiTags, error) {
	var tags EmojiTags
	if err := llmjson.Unmarshal(raw, &tags); err != nil {
		return tags, fmt.Errorf("表情分组标签不是合法 JSON: %w", err)
	}
	tags.EmotionTags = normalizeEmojiTags(tags.EmotionTags)
	tags.ContentTags = normalizeEmojiTags(tags.ContentTags)
	if len(tags.EmotionTags) > 5 {
		return tags, fmt.Errorf("表情分组标签的 emotion_tags 最多 5 个")
	}
	if len(tags.ContentTags) == 0 || len(tags.ContentTags) > 5 {
		return tags, fmt.Errorf("表情分组标签的 content_tags 数量必须在 1 到 5 之间")
	}
	return tags.ValidateUpload()
}

func emojiSemanticIndexPath() string {
	if path := strings.TrimSpace(emojiSemanticIndexPathOverride); path != "" {
		return path
	}
	registry := DefaultRegistry()
	registry.mu.RLock()
	mem := registry.mem
	registry.mu.RUnlock()
	if mem != nil {
		if root := strings.TrimSpace(mem.InstanceRoot()); root != "" {
			return filepath.Join(root, filepath.FromSlash(emojiSemanticIndexRelativePath))
		}
	}
	return filepath.FromSlash(emojiSemanticIndexRelativePath)
}

type cachedEmojiTag struct {
	tags         EmojiTags
	contentLabel string
	emotionLabel string
	hasContent   bool
	hasEmotion   bool
}

func makeCachedEmojiTag(tags EmojiTags) cachedEmojiTag {
	entry := cachedEmojiTag{
		tags:       tags,
		hasContent: len(tags.ContentTags) > 0,
		hasEmotion: len(tags.EmotionTags) > 0,
	}
	if entry.hasContent {
		entry.contentLabel = strings.Join(tags.ContentTags, "、")
	}
	if entry.hasEmotion {
		entry.emotionLabel = strings.Join(tags.EmotionTags, "、")
	}
	return entry
}

func (c cachedEmojiTag) labelForAxis(axis string) string {
	switch axis {
	case "content":
		return c.contentLabel
	case "emotion":
		return c.emotionLabel
	default:
		return ""
	}
}

func cloneEmojiTags(tags EmojiTags) EmojiTags {
	var out EmojiTags
	if tags.EmotionTags != nil {
		out.EmotionTags = make([]string, len(tags.EmotionTags))
		copy(out.EmotionTags, tags.EmotionTags)
	}
	if tags.ContentTags != nil {
		out.ContentTags = make([]string, len(tags.ContentTags))
		copy(out.ContentTags, tags.ContentTags)
	}
	return out
}

type emojiVectorMatrixKey struct {
	axisKey  string
	modelKey string
}

type emojiVectorMatrix struct {
	labels        []string
	labelIdx      map[string]int
	dim           int
	vectors       []float64
	extra         map[string][]float64
	invalidLabels map[string]struct{}
	bytes         int64
}

type emojiMatrixCacheEntry struct {
	key      emojiVectorMatrixKey
	matrix   *emojiVectorMatrix
	lastUsed uint64
}

type emojiLabelsCacheEntry struct {
	axisKey  string
	labels   map[string]struct{}
	lastUsed uint64
}

type emojiSemanticStore struct {
	mu          sync.Mutex
	path        string
	db          *sql.DB
	fileInfo    os.FileInfo
	dataVersion int64
	writeGen    uint64
	accessSeq   uint64

	tagsValid bool
	tags      map[string]cachedEmojiTag

	labelsCache   map[string]*emojiLabelsCacheEntry
	matricesCache map[emojiVectorMatrixKey]*emojiMatrixCacheEntry
	matrixBytes   int64
}

func currentEmojiSemanticStore() *emojiSemanticStore {
	cleanPath := filepath.Clean(emojiSemanticIndexPath())
	emojiSemanticStoresMu.Lock()
	store, ok := emojiSemanticStores[cleanPath]
	var evicted []*emojiSemanticStore
	if !ok {
		store = &emojiSemanticStore{
			path:          cleanPath,
			labelsCache:   map[string]*emojiLabelsCacheEntry{},
			matricesCache: map[emojiVectorMatrixKey]*emojiMatrixCacheEntry{},
		}
		emojiSemanticStores[cleanPath] = store
		for len(emojiSemanticStores) > emojiSemanticMaxDBs {
			var oldestPath string
			var oldestSeq uint64
			first := true
			for p := range emojiSemanticStores {
				if p == cleanPath {
					continue
				}
				seq := emojiSemanticStoreUse[p]
				if first || seq < oldestSeq {
					oldestPath = p
					oldestSeq = seq
					first = false
				}
			}
			if first {
				break
			}
			evicted = append(evicted, emojiSemanticStores[oldestPath])
			delete(emojiSemanticStores, oldestPath)
			delete(emojiSemanticStoreUse, oldestPath)
		}
	}
	emojiSemanticStoreSeq++
	emojiSemanticStoreUse[cleanPath] = emojiSemanticStoreSeq
	emojiSemanticStoresMu.Unlock()

	for _, old := range evicted {
		old.mu.Lock()
		old.closeLocked()
		old.mu.Unlock()
	}
	return store
}

func (s *emojiSemanticStore) invalidateCachesLocked() {
	s.tagsValid = false
	s.tags = nil
	s.labelsCache = map[string]*emojiLabelsCacheEntry{}
	s.matricesCache = map[emojiVectorMatrixKey]*emojiMatrixCacheEntry{}
	s.matrixBytes = 0
}

func (s *emojiSemanticStore) closeLocked() {
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
	}
	s.fileInfo = nil
	s.dataVersion = 0
	s.invalidateCachesLocked()
}

func (s *emojiSemanticStore) ensureOpenLocked(createIfMissing bool) (bool, error) {
	info, statErr := os.Stat(s.path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			if s.db != nil {
				s.closeLocked()
			}
			if !createIfMissing {
				return false, nil
			}
		} else {
			return false, statErr
		}
	} else if s.db != nil {
		if s.fileInfo != nil && os.SameFile(s.fileInfo, info) {
			var dv int64
			if err := s.db.QueryRow(`PRAGMA data_version`).Scan(&dv); err == nil {
				if dv != s.dataVersion {
					s.invalidateCachesLocked()
					s.dataVersion = dv
				}
				return true, nil
			}
		}
		s.closeLocked()
	}

	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return false, err
	}
	db, err := sqlite.Open(s.path, "cache_size=-2048", "temp_store=MEMORY", "busy_timeout=5000")
	if err != nil {
		return false, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS vectors (
		config TEXT, description TEXT, space TEXT, vector TEXT,
		PRIMARY KEY (config, description, space)
	)`); err != nil {
		_ = db.Close()
		return false, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS emoji_tags (
		image_hash TEXT PRIMARY KEY, tags TEXT NOT NULL
	)`); err != nil {
		_ = db.Close()
		return false, err
	}
	var dv int64
	if err := db.QueryRow(`PRAGMA data_version`).Scan(&dv); err != nil {
		_ = db.Close()
		return false, err
	}
	fileInfo, err := os.Stat(s.path)
	if err != nil {
		_ = db.Close()
		return false, err
	}
	s.db = db
	s.fileInfo = fileInfo
	s.dataVersion = dv
	s.invalidateCachesLocked()
	return true, nil
}

func (s *emojiSemanticStore) putLabelsLocked(axisKey string, labels map[string]struct{}) {
	s.accessSeq++
	s.labelsCache[axisKey] = &emojiLabelsCacheEntry{
		axisKey:  axisKey,
		labels:   labels,
		lastUsed: s.accessSeq,
	}
	for len(s.labelsCache) > emojiSemanticMaxAxisLabels {
		var oldestKey string
		var oldestSeq uint64
		first := true
		for k, entry := range s.labelsCache {
			if k == axisKey {
				continue
			}
			if first || entry.lastUsed < oldestSeq {
				oldestKey = k
				oldestSeq = entry.lastUsed
				first = false
			}
		}
		if first {
			break
		}
		delete(s.labelsCache, oldestKey)
	}
}

func (s *emojiSemanticStore) putMatrixLocked(key emojiVectorMatrixKey, mat *emojiVectorMatrix) {
	if prev, ok := s.matricesCache[key]; ok {
		s.matrixBytes -= prev.matrix.bytes
		delete(s.matricesCache, key)
	}
	s.accessSeq++
	s.matricesCache[key] = &emojiMatrixCacheEntry{
		key:      key,
		matrix:   mat,
		lastUsed: s.accessSeq,
	}
	s.matrixBytes += mat.bytes

	for len(s.matricesCache) > emojiSemanticMaxVectorMatrices ||
		(s.matrixBytes > emojiSemanticMaxVectorBytes && len(s.matricesCache) > 1) {
		var oldestKey emojiVectorMatrixKey
		var oldestSeq uint64
		first := true
		for k, entry := range s.matricesCache {
			if k == key {
				continue
			}
			if first || entry.lastUsed < oldestSeq {
				oldestKey = k
				oldestSeq = entry.lastUsed
				first = false
			}
		}
		if first {
			break
		}
		s.matrixBytes -= s.matricesCache[oldestKey].matrix.bytes
		delete(s.matricesCache, oldestKey)
	}
}

func (s *emojiSemanticStore) loadMatrixLocked(key emojiVectorMatrixKey) (*emojiVectorMatrix, error) {
	rows, err := s.db.Query(`SELECT description, vector FROM vectors WHERE config = ? AND space = ?`,
		key.axisKey, key.modelKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	mat := &emojiVectorMatrix{
		labelIdx: map[string]int{},
	}
	var scratch []float64
	for rows.Next() {
		var label, encoded string
		if err := rows.Scan(&label, &encoded); err != nil {
			return nil, err
		}
		scratch = scratch[:0]
		if err := json.Unmarshal([]byte(encoded), &scratch); err != nil {
			continue
		}
		norm := vectorNorm(scratch)
		if len(scratch) == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) || norm == 0 {
			if mat.invalidLabels == nil {
				mat.invalidLabels = map[string]struct{}{}
			}
			mat.invalidLabels[label] = struct{}{}
			continue
		}
		if mat.dim == 0 {
			mat.dim = len(scratch)
		}
		if len(scratch) != mat.dim {
			if mat.extra == nil {
				mat.extra = map[string][]float64{}
			}
			unit := make([]float64, len(scratch))
			for i, v := range scratch {
				unit[i] = v / norm
			}
			mat.extra[label] = unit
			mat.bytes += int64(len(unit))*8 + int64(len(label)) + 48
			continue
		}
		rowIdx := len(mat.labels)
		mat.labels = append(mat.labels, label)
		mat.labelIdx[label] = rowIdx
		offset := len(mat.vectors)
		need := offset + mat.dim
		if cap(mat.vectors) < need {
			newCap := cap(mat.vectors) * 2
			if newCap < need {
				newCap = need
			}
			grown := make([]float64, need, newCap)
			copy(grown, mat.vectors)
			mat.vectors = grown
		} else {
			mat.vectors = mat.vectors[:need]
		}
		dst := mat.vectors[offset:need]
		for i, v := range scratch {
			dst[i] = v / norm
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	mat.bytes += int64(cap(mat.vectors))*8 + int64(len(mat.labels))*64
	return mat, nil
}

func (s *emojiSemanticStore) getTags() (map[string]cachedEmojiTag, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	exists, err := s.ensureOpenLocked(false)
	if err != nil {
		return nil, err
	}
	if !exists {
		return map[string]cachedEmojiTag{}, nil
	}
	if s.tagsValid {
		return s.tags, nil
	}
	rows, err := s.db.Query(`SELECT image_hash, tags FROM emoji_tags`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]cachedEmojiTag{}
	for rows.Next() {
		var hash, raw string
		if err := rows.Scan(&hash, &raw); err != nil {
			return nil, err
		}
		var tags EmojiTags
		if err := json.Unmarshal([]byte(raw), &tags); err != nil {
			continue
		}
		out[hash] = makeCachedEmojiTag(tags)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.tags = out
	s.tagsValid = true
	return out, nil
}

func (s *emojiSemanticStore) saveTags(emojiHash string, tags EmojiTags) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.ensureOpenLocked(true); err != nil {
		return err
	}
	encoded, err := json.Marshal(tags)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO emoji_tags(image_hash, tags) VALUES(?,?)`,
		emojiHash, string(encoded)); err != nil {
		return err
	}
	s.writeGen++
	if s.tagsValid {
		next := make(map[string]cachedEmojiTag, len(s.tags)+1)
		for k, v := range s.tags {
			next[k] = v
		}
		next[emojiHash] = makeCachedEmojiTag(cloneEmojiTags(tags))
		s.tags = next
	}
	return nil
}

func (s *emojiSemanticStore) getAxisLabels(axisKey string) (map[string]struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	exists, err := s.ensureOpenLocked(false)
	if err != nil {
		return nil, err
	}
	if !exists {
		return map[string]struct{}{}, nil
	}
	if entry, ok := s.labelsCache[axisKey]; ok {
		s.accessSeq++
		entry.lastUsed = s.accessSeq
		return entry.labels, nil
	}
	rows, err := s.db.Query(`SELECT DISTINCT description FROM vectors WHERE config = ?`, axisKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	labels := map[string]struct{}{}
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, err
		}
		labels[label] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.putLabelsLocked(axisKey, labels)
	return labels, nil
}

func (s *emojiSemanticStore) getVectorMatrix(axisKey, modelKey string) (*emojiVectorMatrix, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	exists, err := s.ensureOpenLocked(false)
	if err != nil {
		return nil, err
	}
	if !exists {
		return &emojiVectorMatrix{}, nil
	}
	key := emojiVectorMatrixKey{axisKey: axisKey, modelKey: modelKey}
	if entry, ok := s.matricesCache[key]; ok {
		s.accessSeq++
		entry.lastUsed = s.accessSeq
		return entry.matrix, nil
	}
	mat, err := s.loadMatrixLocked(key)
	if err != nil {
		return nil, err
	}
	if mat.bytes <= emojiSemanticMaxVectorBytes {
		s.putMatrixLocked(key, mat)
	}
	return mat, nil
}

func (s *emojiSemanticStore) saveVector(axisKey, label, modelKey string, vector []float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.ensureOpenLocked(true); err != nil {
		return err
	}
	encoded, err := json.Marshal(vector)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO vectors(config, description, space, vector) VALUES(?,?,?,?)`,
		axisKey, label, modelKey, string(encoded)); err != nil {
		return err
	}
	s.writeGen++
	if entry, ok := s.labelsCache[axisKey]; ok {
		if _, exists := entry.labels[label]; !exists {
			next := make(map[string]struct{}, len(entry.labels)+1)
			for k := range entry.labels {
				next[k] = struct{}{}
			}
			next[label] = struct{}{}
			s.accessSeq++
			entry.labels = next
			entry.lastUsed = s.accessSeq
		}
	}
	matKey := emojiVectorMatrixKey{axisKey: axisKey, modelKey: modelKey}
	if prev, ok := s.matricesCache[matKey]; ok {
		s.matrixBytes -= prev.matrix.bytes
		delete(s.matricesCache, matKey)
	}
	return nil
}

func readEmojiSemanticIndexLabels(axisKey string) (map[string]struct{}, error) {
	return currentEmojiSemanticStore().getAxisLabels(axisKey)
}

func readEmojiSemanticMatrix(axisKey, modelKey string) (*emojiVectorMatrix, error) {
	return currentEmojiSemanticStore().getVectorMatrix(axisKey, modelKey)
}

func saveEmojiSemanticVector(configKey, label, space string, vector []float64) error {
	return currentEmojiSemanticStore().saveVector(configKey, label, space, vector)
}

func getCachedEmojiTags() (map[string]cachedEmojiTag, error) {
	return currentEmojiSemanticStore().getTags()
}

// GetEmojiTags 读取表情包的分组标签；未索引时返回 false
func GetEmojiTags(emojiHash string) (EmojiTags, bool) {
	tagsByHash, err := getCachedEmojiTags()
	if err != nil {
		return EmojiTags{}, false
	}
	entry, ok := tagsByHash[strings.TrimSpace(emojiHash)]
	if !ok {
		return EmojiTags{}, false
	}
	return cloneEmojiTags(entry.tags), true
}

func saveEmojiTags(emojiHash string, tags EmojiTags) error {
	return currentEmojiSemanticStore().saveTags(emojiHash, tags)
}

type emojiSemanticEmbedding struct {
	client   llm.EmbeddingClient
	resolved llm.ResolvedRoute
}

func (r *Registry) semanticEmbedding(ctx context.Context, requestType, sessionID string) (emojiSemanticEmbedding, error) {
	r.mu.RLock()
	router := r.router
	r.mu.RUnlock()
	if router == nil || !router.HasTaskModels(llm.TaskEmbedding) {
		return emojiSemanticEmbedding{}, fmt.Errorf("未配置表情语义匹配所需的 Embedding 模型")
	}
	resolved, client, err := router.NewEmbeddingClientForTaskRequest(ctx, llm.TaskEmbedding, requestType, sessionID)
	if err != nil {
		return emojiSemanticEmbedding{}, err
	}
	return emojiSemanticEmbedding{client: client, resolved: resolved}, nil
}

func (r *Registry) semanticConfigKey(ctx context.Context) string {
	r.mu.RLock()
	router := r.router
	r.mu.RUnlock()
	if router == nil || !router.HasTaskModels(llm.TaskEmbedding) {
		return ""
	}
	resolved, err := router.Resolve(ctx, llm.TaskEmbedding)
	if err != nil {
		return ""
	}
	return semanticConfigKey(resolved)
}

func semanticConfigKey(resolved llm.ResolvedRoute) string {
	payload := []any{
		resolved.MaiBotModel,
		resolved.Config.Model,
		resolved.Config.ProviderName,
		resolved.Config.BaseURL,
	}
	encoded, _ := json.Marshal(payload)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func semanticModelKey(resolved llm.ResolvedRoute, embedding []float64, model, identifier, provider string) string {
	input := llm.EmbeddingFingerprintInput{
		Model:           model,
		Provider:        provider,
		ModelIdentifier: identifier,
		BaseURL:         resolved.Config.BaseURL,
		Dimension:       len(embedding),
	}
	if fingerprint, err := llm.BuildEmbeddingFingerprint(input); err == nil {
		return fingerprint.Hash
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", model, identifier, provider, len(embedding))))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func (r *Registry) vlmTaskConfigured() bool {
	r.mu.RLock()
	router := r.router
	r.mu.RUnlock()
	return router != nil && router.HasTaskModels(llm.TaskVLM)
}

func emojiSemanticAxisKey(configKey, axis string) string {
	return configKey + ":emoji-tags-v2:" + axis
}

func (r *Registry) indexEmoji(ctx context.Context, emoji *Emoji, configKey string) {
	if r == nil || emoji == nil {
		return
	}
	tags, ok := GetEmojiTags(emoji.FileHash)
	if !ok && r.vlmTaskConfigured() {
		emojiSemanticTagLock.Lock()
		tags, ok = GetEmojiTags(emoji.FileHash)
		if !ok {
			raw, err := r.AnalyzeEmojiImage(ctx, emoji, "emoji_grouped_tags")
			if err == nil {
				tags, err = validateEmojiTags(raw)
			}
			if err == nil {
				if saveErr := saveEmojiTags(emoji.FileHash, tags); saveErr != nil {
					zap.L().Warn("表情包分组标签写入失败", zap.String("hash", emoji.FileHash), zap.Error(saveErr))
				} else {
					ok = true
				}
			} else {
				zap.L().Warn("表情包分组标签生成失败，下次维护时重试", zap.String("hash", emoji.FileHash), zap.Error(err))
			}
		}
		emojiSemanticTagLock.Unlock()
	}
	if configKey == "" || !ok {
		return
	}
	for axis, label := range tags.embeddingTexts() {
		r.indexEmojiDescription(ctx, label, configKey, axis)
	}
}

func (r *Registry) indexEmojiDescription(ctx context.Context, label, configKey, axis string) {
	emojiSemanticIndexLock.Lock()
	defer emojiSemanticIndexLock.Unlock()
	axisKey := emojiSemanticAxisKey(configKey, axis)
	embedding, err := r.semanticEmbedding(ctx, "emoji.index", "")
	if err != nil {
		return
	}
	if semanticConfigKey(embedding.resolved) != configKey {
		return
	}
	indexed, err := readEmojiSemanticIndexLabels(axisKey)
	if err != nil {
		return
	}
	if _, ok := indexed[label]; ok {
		return
	}
	result, err := embedding.client.EmbedText(ctx, label)
	if err != nil {
		zap.L().Warn("表情包描述索引计算失败，下次维护时重试", zap.String("label", label), zap.Error(err))
		return
	}
	if len(result.Embedding) == 0 || !finiteVector(result.Embedding) || !nonZeroVector(result.Embedding) {
		zap.L().Warn("表情描述嵌入向量无效", zap.String("label", label))
		return
	}
	if r.semanticConfigKey(ctx) != configKey {
		return
	}
	modelKey := semanticModelKey(embedding.resolved, result.Embedding, result.Model, result.ModelIdentifier, result.APIProvider)
	if err := saveEmojiSemanticVector(axisKey, label, modelKey, result.Embedding); err != nil {
		zap.L().Warn("表情包描述向量写入失败", zap.String("label", label), zap.Error(err))
	}
}

func finiteVector(vector []float64) bool {
	for _, value := range vector {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return false
		}
	}
	return true
}

func nonZeroVector(vector []float64) bool {
	for _, value := range vector {
		if value != 0 {
			return true
		}
	}
	return false
}

// ScheduleEmojiIndex 注册提交后异步排队索引，注册流程无需等待模型请求
func ScheduleEmojiIndex(emojiHash string) {
	emojiHash = strings.TrimSpace(emojiHash)
	if emojiHash == "" {
		return
	}
	registry := DefaultRegistry()
	if !registry.vlmTaskConfigured() && registry.semanticConfigKey(context.Background()) == "" {
		return
	}
	emojiSemanticPendingMu.Lock()
	if _, ok := emojiSemanticPending[emojiHash]; ok {
		emojiSemanticPendingMu.Unlock()
		return
	}
	emojiSemanticPending[emojiHash] = struct{}{}
	emojiSemanticPendingMu.Unlock()
	go func() {
		defer func() {
			emojiSemanticPendingMu.Lock()
			delete(emojiSemanticPending, emojiHash)
			emojiSemanticPendingMu.Unlock()
		}()
		ctx := context.Background()
		mgr := registry.Manager()
		if mgr == nil {
			return
		}
		emoji, err := mgr.GetByHash(ctx, emojiHash)
		if err != nil || emoji == nil {
			return
		}
		embedding, err := registry.semanticEmbedding(ctx, "emoji.index", "")
		if err != nil {
			return
		}
		registry.indexEmoji(ctx, emoji, semanticConfigKey(embedding.resolved))
	}()
}

// BackfillEmojiIndex 每轮只补一小批，失败条目下一轮轮转重试
func BackfillEmojiIndex() {
	registry := DefaultRegistry()
	ctx := context.Background()
	embedding, configErr := registry.semanticEmbedding(ctx, "emoji.index", "")
	configKey := ""
	if configErr == nil {
		configKey = semanticConfigKey(embedding.resolved)
	}
	canTag := registry.vlmTaskConfigured()
	if !canTag && configKey == "" {
		return
	}
	tagsByHash, err := getCachedEmojiTags()
	if err != nil {
		zap.L().Warn("读取表情包分组标签失败", zap.Error(err))
		return
	}
	indexed := map[string]map[string]struct{}{}
	if configKey != "" {
		for _, axis := range []string{"emotion", "content"} {
			labels, err := readEmojiSemanticIndexLabels(emojiSemanticAxisKey(configKey, axis))
			if err != nil {
				return
			}
			indexed[axis] = labels
		}
	}
	mgr := registry.Manager()
	if mgr == nil {
		return
	}
	emojis := mgr.pool()
	sort.SliceStable(emojis, func(i, j int) bool { return emojis[i].FileHash < emojis[j].FileHash })
	if len(emojis) == 0 {
		return
	}
	emojiSemanticBackfillMu.Lock()
	cursor := emojiSemanticBackfillCursor % len(emojis)
	emojiSemanticBackfillMu.Unlock()
	attempted := 0
	for offset := 0; offset < len(emojis); offset++ {
		index := (cursor + offset) % len(emojis)
		emoji := emojis[index]
		tagEntry, hasTags := tagsByHash[emoji.FileHash]
		needsVectors := false
		if hasTags && configKey != "" {
			if tagEntry.hasContent {
				if _, ok := indexed["content"][tagEntry.contentLabel]; !ok {
					needsVectors = true
				}
			}
			if !needsVectors && tagEntry.hasEmotion {
				if _, ok := indexed["emotion"][tagEntry.emotionLabel]; !ok {
					needsVectors = true
				}
			}
		}
		if !((canTag && !hasTags) || needsVectors) {
			continue
		}
		registry.indexEmoji(ctx, &emoji, configKey)
		emojiSemanticBackfillMu.Lock()
		emojiSemanticBackfillCursor = cursor + offset + 1
		emojiSemanticBackfillMu.Unlock()
		attempted++
		if attempted >= emojiSemanticBackfillBatch {
			break
		}
	}
}

// MatchEmojiDescription 按情绪或画面描述匹配表情包，返回表情哈希
func MatchEmojiDescription(ctx context.Context, emotion, sessionID, content string) (string, error) {
	queries := map[string]string{}
	if strings.TrimSpace(emotion) != "" {
		queries["emotion"] = strings.TrimSpace(emotion)
	}
	if strings.TrimSpace(content) != "" {
		queries["content"] = strings.TrimSpace(content)
	}
	if len(queries) == 0 {
		return "", fmt.Errorf("请提供表情的情绪或画面内容")
	}
	registry := DefaultRegistry()
	embedding, err := registry.semanticEmbedding(ctx, "emoji.attach.semantic", sessionID)
	if err != nil {
		return "", err
	}
	configKey := semanticConfigKey(embedding.resolved)
	if configKey == "" {
		return "", fmt.Errorf("未配置表情语义匹配所需的 Embedding 模型")
	}
	tagsByHash, err := getCachedEmojiTags()
	if err != nil {
		return "", err
	}
	mgr := registry.Manager()
	if mgr == nil {
		return "", fmt.Errorf("表情包管理器未初始化")
	}
	pool := mgr.pool()
	candidates := make(map[string]cachedEmojiTag, len(pool))
	emojisByHash := make(map[string]Emoji, len(pool))
	for _, emoji := range pool {
		emojisByHash[emoji.FileHash] = emoji
		tagEntry, ok := tagsByHash[emoji.FileHash]
		if !ok {
			continue
		}
		candidates[emoji.FileHash] = tagEntry
	}
	axes := make([]string, 0, len(queries))
	for axis := range queries {
		axes = append(axes, axis)
	}
	sort.Strings(axes)
	for _, axis := range axes {
		labels, err := readEmojiSemanticIndexLabels(emojiSemanticAxisKey(configKey, axis))
		if err != nil {
			return "", err
		}
		for hash, tagEntry := range candidates {
			if _, ok := labels[tagEntry.labelForAxis(axis)]; !ok {
				delete(candidates, hash)
			}
		}
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("当前没有完成所需维度向量索引的可用表情包")
	}
	type queryResult struct {
		axis   string
		result llm.EmbeddingResult
	}
	results := make([]queryResult, 0, len(axes))
	for _, axis := range axes {
		result, err := embedding.client.EmbedText(ctx, queries[axis])
		if err != nil {
			return "", err
		}
		results = append(results, queryResult{axis: axis, result: result})
	}
	if registry.semanticConfigKey(ctx) != configKey {
		return "", fmt.Errorf("表情语义匹配期间 Embedding 模型配置发生变化")
	}
	totals := make(map[string]float64, len(candidates))
	for hash := range candidates {
		totals[hash] = 0
	}
	for _, query := range results {
		modelKey := semanticModelKey(embedding.resolved, query.result.Embedding, query.result.Model,
			query.result.ModelIdentifier, query.result.APIProvider)
		mat, err := readEmojiSemanticMatrix(emojiSemanticAxisKey(configKey, query.axis), modelKey)
		if err != nil {
			return "", err
		}
		scores, matchedCount, err := scoreEmojiCandidatesFromMatrix(query.result.Embedding, totals, candidates, query.axis, mat)
		if matchedCount == 0 {
			return "", fmt.Errorf("当前 Embedding 模型空间中没有已索引的可用表情包")
		}
		if err != nil {
			return "", err
		}
		for hash := range totals {
			if score, ok := scores[hash]; ok {
				totals[hash] += score
			} else {
				delete(totals, hash)
			}
		}
	}
	scores := make(map[string]float64, len(totals))
	for hash, total := range totals {
		scores[hash] = total / float64(len(queries))
	}
	if len(scores) == 0 {
		return "", fmt.Errorf("当前 Embedding 模型空间中没有已索引的可用表情包")
	}
	return selectEmojiMatch(scores, emojisByHash, time.Now(), mgr.recentEmojiHashes()), nil
}

const (
	emojiCooldownSeconds     = 600.0
	emojiRecentUseWeight     = 0.2
	emojiMatchScoreWindow    = 0.1
	emojiMatchTemperature    = 0.05
	emojiMatchCandidateLimit = 10
)

// selectEmojiMatch 在相近高分候选中按分数与冷却加权抽样
func selectEmojiMatch(scores map[string]float64, emojis map[string]Emoji, now time.Time, recentHashes []string) string {
	ranked := make([]string, 0, len(scores))
	for hash := range scores {
		ranked = append(ranked, hash)
	}
	sort.Slice(ranked, func(i, j int) bool { return scores[ranked[i]] > scores[ranked[j]] })
	if len(ranked) > emojiMatchCandidateLimit {
		ranked = ranked[:emojiMatchCandidateLimit]
	}
	bestScore := scores[ranked[0]]
	candidates := make([]string, 0, len(ranked))
	for _, hash := range ranked {
		if bestScore-scores[hash] <= emojiMatchScoreWindow {
			candidates = append(candidates, hash)
		}
	}
	sendsSinceUse := make(map[string]int, len(recentHashes))
	for index, hash := range recentHashes {
		sendsSinceUse[hash] = len(recentHashes) - index - 1
	}
	weights := make([]float64, len(candidates))
	for index, hash := range candidates {
		recovery := 1.0
		if emoji, ok := emojis[hash]; ok && emoji.LastUsedTime != nil {
			recovery = math.Min(1, math.Max(0, now.Sub(*emoji.LastUsedTime).Seconds()/emojiCooldownSeconds))
		}
		sends, ok := sendsSinceUse[hash]
		if !ok {
			sends = recentEmojiWindow
		}
		countRecovery := math.Min(1, float64(sends)/float64(recentEmojiWindow))
		cooldownWeight := emojiRecentUseWeight + (1-emojiRecentUseWeight)*math.Min(recovery, countRecovery)
		weights[index] = math.Exp((scores[hash]-bestScore)/emojiMatchTemperature) * cooldownWeight
	}
	return candidates[weightedEmojiIndex(weights)]
}

func weightedEmojiIndex(weights []float64) int {
	total := 0.0
	for _, weight := range weights {
		if weight > 0 {
			total += weight
		}
	}
	if total <= 0 {
		return 0
	}
	target := rand.Float64() * total
	for index, weight := range weights {
		if weight <= 0 {
			continue
		}
		target -= weight
		if target <= 0 {
			return index
		}
	}
	for index := len(weights) - 1; index >= 0; index-- {
		if weights[index] > 0 {
			return index
		}
	}
	return 0
}

func scoreEmojiCandidatesFromMatrix(
	query []float64,
	totals map[string]float64,
	candidates map[string]cachedEmojiTag,
	axis string,
	mat *emojiVectorMatrix,
) (map[string]float64, int, error) {
	if mat == nil {
		return nil, 0, nil
	}
	queryUnit, queryOK := normalizeVector(query)
	scores := make(map[string]float64, len(totals))
	matchedCount := 0
	queryDim := len(queryUnit)
	for hash := range totals {
		label := candidates[hash].labelForAxis(axis)
		if rowIdx, ok := mat.labelIdx[label]; ok {
			matchedCount++
			if queryOK && mat.dim == queryDim {
				off := rowIdx * mat.dim
				scores[hash] = dotProductFloat64(queryUnit, mat.vectors[off:off+mat.dim])
			}
			continue
		}
		if mat.extra != nil {
			if vec, ok := mat.extra[label]; ok {
				matchedCount++
				if queryOK && len(vec) == queryDim {
					scores[hash] = dotProductFloat64(queryUnit, vec)
				}
				continue
			}
		}
		if mat.invalidLabels != nil {
			if _, ok := mat.invalidLabels[label]; ok {
				matchedCount++
			}
		}
	}
	if matchedCount == 0 {
		return nil, 0, nil
	}
	if !queryOK || len(scores) == 0 {
		return nil, matchedCount, fmt.Errorf("表情包语义匹配没有有效向量")
	}
	return scores, matchedCount, nil
}

func normalizeVector(vector []float64) ([]float64, bool) {
	if len(vector) == 0 {
		return nil, false
	}
	norm := vectorNorm(vector)
	if math.IsNaN(norm) || math.IsInf(norm, 0) || norm == 0 {
		return nil, false
	}
	unit := make([]float64, len(vector))
	for i, value := range vector {
		unit[i] = value / norm
	}
	return unit, true
}

func dotProductFloat64(a, b []float64) float64 {
	n := len(a)
	if n == 0 || len(b) < n {
		return 0
	}
	_ = b[n-1]
	var s0, s1, s2, s3, s4, s5, s6, s7 float64
	i := 0
	for ; i+7 < n; i += 8 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
		s4 += a[i+4] * b[i+4]
		s5 += a[i+5] * b[i+5]
		s6 += a[i+6] * b[i+6]
		s7 += a[i+7] * b[i+7]
	}
	sum := ((s0 + s1) + (s2 + s3)) + ((s4 + s5) + (s6 + s7))
	for ; i < n; i++ {
		sum += a[i] * b[i]
	}
	return sum
}

func vectorNorm(vector []float64) float64 {
	n := len(vector)
	if n == 0 {
		return 0
	}
	var s0, s1, s2, s3 float64
	i := 0
	for ; i+3 < n; i += 4 {
		v0, v1, v2, v3 := vector[i], vector[i+1], vector[i+2], vector[i+3]
		s0 += v0 * v0
		s1 += v1 * v1
		s2 += v2 * v2
		s3 += v3 * v3
	}
	sum := (s0 + s1) + (s2 + s3)
	for ; i < n; i++ {
		v := vector[i]
		sum += v * v
	}
	return math.Sqrt(sum)
}
