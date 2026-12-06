package imagememory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"MaiGo/internal/A_memorix/core/storage"
)

// SearchRequest 对齐 Python search 的关键字参数
type SearchRequest struct {
	ImageBytes          []byte
	ContentHash         string
	CurrentOccurrenceID string
	ChatIDs             []string
	CandidateLimit      int
	SimilarityThreshold float64
	SessionID           string
}

// Search 对齐 Python search，按可见范围检索相似图片
func (r *ImageMemoryRuntime) Search(ctx context.Context, request SearchRequest) (map[string]any, error) {
	started := time.Now()
	timings := map[string]float64{}
	visible, err := r.metadataStore.ListVisibleImageOccurrences(request.ChatIDs, request.CurrentOccurrenceID)
	if err != nil {
		return nil, err
	}
	occurrencesByAsset := map[string][]map[string]any{}
	assetOrder := make([]string, 0, len(visible))
	for _, occurrence := range visible {
		assetID := rowString(occurrence, "asset_id")
		if _, ok := occurrencesByAsset[assetID]; !ok {
			assetOrder = append(assetOrder, assetID)
		}
		occurrencesByAsset[assetID] = append(occurrencesByAsset[assetID], occurrence)
	}
	if len(occurrencesByAsset) == 0 {
		status, err := r.EnsureEmbeddingSpace(ctx)
		if err != nil {
			return nil, err
		}
		elapsed := round2(float64(time.Since(started).Nanoseconds()) / 1e6)
		statusText := rowString(status, "status")
		errorText := ""
		if statusText != "ready" {
			errorText = stringOr(status["message"], "")
		}
		return map[string]any{
			"status":               statusText,
			"query_asset_id":       "",
			"hits":                 []map[string]any{},
			"related_memory_count": 0,
			"success":              statusText == "ready",
			"error":                errorText,
			"timings_ms": map[string]float64{
				"scope":         elapsed,
				"embedding":     0,
				"vector_search": 0,
				"expansion":     0,
				"total":         elapsed,
			},
		}, nil
	}
	var queryAsset map[string]any
	if request.ContentHash != "" {
		queryAsset, err = r.metadataStore.GetImageAssetByHash(request.ContentHash)
		if err != nil {
			return nil, err
		}
	}
	if len(request.ImageBytes) > 0 {
		queryAsset, err = r.metadataStore.GetImageAssetByHash(ContentHash(request.ImageBytes))
		if err != nil {
			return nil, err
		}
	}
	queryAssetID := rowString(queryAsset, "asset_id")
	hits := map[string]map[string]any{}
	hitOrder := make([]string, 0, len(assetOrder)+1)
	if queryAssetID != "" {
		if _, ok := occurrencesByAsset[queryAssetID]; ok {
			hits[queryAssetID] = map[string]any{"asset_id": queryAssetID, "match_kind": "exact_hash", "similarity": 1.0}
			hitOrder = append(hitOrder, queryAssetID)
		}
	}
	timings["scope"] = round2(float64(time.Since(started).Nanoseconds()) / 1e6)
	stageStarted := time.Now()
	status, err := r.EnsureEmbeddingSpace(ctx)
	if err != nil {
		return nil, err
	}
	store := r.VectorStore()
	statusText := rowString(status, "status")
	var queryVector []float32
	hasQueryVector := false
	if statusText == "ready" && store != nil {
		if len(request.ImageBytes) > 0 {
			inspected, inspectErr := r.assetStore.Inspect(request.ImageBytes)
			if inspectErr != nil {
				return nil, inspectErr
			}
			encoded, embedErr := r.embedder.Embed(ctx, request.ImageBytes, inspected.MIMEType, request.SessionID)
			if embedErr != nil {
				return nil, embedErr
			}
			queryVector = embeddingVector(encoded)
			hasQueryVector = queryVector != nil
		} else if queryAssetID != "" {
			vectors, vectorErr := store.GetVectors([]string{queryAssetID})
			if vectorErr != nil {
				return nil, vectorErr
			}
			queryVector = vectors[queryAssetID]
			if queryVector != nil {
				hasQueryVector = true
			}
			if !hasQueryVector && queryAsset != nil {
				payload, readErr := r.assetStore.ReadBytes(rowString(queryAsset, "storage_key"))
				if readErr != nil {
					return nil, readErr
				}
				encoded, embedErr := r.embedder.Embed(ctx, payload, rowString(queryAsset, "mime_type"), request.SessionID)
				if embedErr != nil {
					return nil, embedErr
				}
				queryVector = embeddingVector(encoded)
				hasQueryVector = queryVector != nil
			}
		}
		if hasQueryVector {
			timings["embedding"] = round2(float64(time.Since(stageStarted).Nanoseconds()) / 1e6)
			stageStarted = time.Now()
			allowedIDs := append([]string{}, assetOrder...)
			ids, scores, searchErr := store.Search(queryVector, max(1, request.CandidateLimit), true, allowedIDs)
			if searchErr != nil {
				return nil, searchErr
			}
			for index, assetID := range ids {
				if index >= len(scores) {
					break
				}
				similarity := scores[index]
				if similarity < request.SimilarityThreshold {
					continue
				}
				if assetID == queryAssetID && hits[assetID] != nil {
					continue
				}
				if _, exists := hits[assetID]; !exists {
					hitOrder = append(hitOrder, assetID)
				}
				hits[assetID] = map[string]any{
					"asset_id":   assetID,
					"match_kind": "visual_similar",
					"similarity": similarity,
				}
			}
		}
	}
	if _, ok := timings["embedding"]; !ok {
		timings["embedding"] = round2(float64(time.Since(stageStarted).Nanoseconds()) / 1e6)
	}
	if hasQueryVector {
		timings["vector_search"] = round2(float64(time.Since(stageStarted).Nanoseconds()) / 1e6)
	} else {
		timings["vector_search"] = 0
	}
	stageStarted = time.Now()
	ordered := make([]map[string]any, 0, len(hitOrder))
	for _, assetID := range hitOrder {
		ordered = append(ordered, hits[assetID])
	}
	sort.SliceStable(ordered, func(left int, right int) bool {
		return ordered[left]["similarity"].(float64) > ordered[right]["similarity"].(float64)
	})
	limit := max(1, request.CandidateLimit)
	if len(ordered) < limit {
		limit = len(ordered)
	}
	selectedHits := ordered[:limit]
	hitAssetIDs := make([]string, 0, len(selectedHits))
	allOccurrenceIDs := make([]string, 0, len(selectedHits))
	occToAsset := make(map[string]string)
	for _, hit := range selectedHits {
		assetID := rowString(hit, "asset_id")
		hitAssetIDs = append(hitAssetIDs, assetID)
		for _, occurrence := range occurrencesByAsset[assetID] {
			occID := rowString(occurrence, "occurrence_id")
			if occID == "" {
				continue
			}
			allOccurrenceIDs = append(allOccurrenceIDs, occID)
			occToAsset[occID] = assetID
		}
	}

	assetsByID, assetErr := r.batchGetImageAssets(hitAssetIDs)
	if assetErr != nil {
		return nil, assetErr
	}
	allLinks, linkErr := r.batchListImageMemoryLinks(allOccurrenceIDs)
	if linkErr != nil {
		return nil, linkErr
	}
	targetContents, contentErr := r.batchTargetContents(allLinks)
	if contentErr != nil {
		return nil, contentErr
	}
	allObservations, observationErr := r.batchListImageObservations(allOccurrenceIDs)
	if observationErr != nil {
		return nil, observationErr
	}

	linksByAsset := make(map[string][]map[string]any, len(selectedHits))
	for _, link := range allLinks {
		if assetID, ok := occToAsset[rowString(link, "occurrence_id")]; ok {
			linksByAsset[assetID] = append(linksByAsset[assetID], link)
		}
	}
	observationsByAsset := make(map[string][]map[string]any, len(selectedHits))
	for _, observation := range allObservations {
		if assetID, ok := occToAsset[rowString(observation, "occurrence_id")]; ok {
			observationsByAsset[assetID] = append(observationsByAsset[assetID], observation)
		}
	}

	expanded := make([]map[string]any, 0, limit)
	relatedCount := 0
	for _, hit := range selectedHits {
		assetID := rowString(hit, "asset_id")
		asset := assetsByID[assetID]
		if asset == nil {
			asset = map[string]any{}
		}
		occurrences := occurrencesByAsset[assetID]
		links := linksByAsset[assetID]
		related := make([]map[string]any, 0, len(links))
		for _, link := range links {
			key := [2]string{rowString(link, "target_type"), rowString(link, "target_id")}
			if content := targetContents[key]; content != nil {
				item := map[string]any{}
				mergeMaps(item, content)
				item["link_kind"] = rowString(link, "link_kind")
				related = append(related, item)
			}
		}
		observations := observationsByAsset[assetID]
		if observations == nil {
			observations = []map[string]any{}
		}
		item := map[string]any{}
		mergeMaps(item, hit)
		item["content_hash"] = rowString(asset, "content_hash")
		item["width"] = int(rowInt64(asset, "width"))
		item["height"] = int(rowInt64(asset, "height"))
		item["occurrences"] = occurrences
		item["observations"] = observations
		item["related_memories"] = related
		expanded = append(expanded, item)
		relatedCount += len(related)
	}
	timings["expansion"] = round2(float64(time.Since(stageStarted).Nanoseconds()) / 1e6)
	timings["total"] = round2(float64(time.Since(started).Nanoseconds()) / 1e6)
	errorText := ""
	if statusText != "ready" {
		errorText = stringOr(status["message"], "")
	}
	return map[string]any{
		"status":               statusText,
		"success":              statusText == "ready" || len(expanded) > 0,
		"error":                errorText,
		"query_asset_id":       queryAssetID,
		"hits":                 expanded,
		"timings_ms":           timings,
		"related_memory_count": relatedCount,
	}, nil
}

// Get 对齐 Python get，返回资产、出现记录、认知与关联
func (r *ImageMemoryRuntime) Get(assetID string, chatIDs []string) (map[string]any, error) {
	asset, err := r.metadataStore.GetImageAsset(assetID)
	if err != nil {
		return nil, err
	}
	if asset == nil || rowString(asset, "status") != "active" {
		return map[string]any{"success": false, "error": "图片不存在"}, nil
	}
	occurrences, err := r.listVisibleImageOccurrencesForAsset(assetID, chatIDs)
	if err != nil {
		return nil, err
	}
	if chatIDs != nil && len(occurrences) == 0 {
		return map[string]any{"success": false, "error": "当前范围不可见该图片"}, nil
	}
	occurrenceIDs := make([]string, 0, len(occurrences))
	for _, occurrence := range occurrences {
		occurrenceIDs = append(occurrenceIDs, rowString(occurrence, "occurrence_id"))
	}
	links, err := r.batchListImageMemoryLinks(occurrenceIDs)
	if err != nil {
		return nil, err
	}
	observations, err := r.batchListImageObservations(occurrenceIDs)
	if err != nil {
		return nil, err
	}
	targetContents, err := r.batchTargetContents(links)
	if err != nil {
		return nil, err
	}
	enrichedLinks := make([]map[string]any, 0, len(links))
	for _, link := range links {
		content := targetContents[[2]string{rowString(link, "target_type"), rowString(link, "target_id")}]
		item := map[string]any{}
		mergeMaps(item, link)
		item["memory"] = content
		enrichedLinks = append(enrichedLinks, item)
	}
	return map[string]any{
		"success":      true,
		"asset":        asset,
		"occurrences":  occurrences,
		"observations": observations,
		"links":        enrichedLinks,
	}, nil
}

const imageSQLBatchSize = 900

func imageSQLPlaceholders(count int) string {
	if count <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

func (r *ImageMemoryRuntime) listVisibleImageOccurrencesForAsset(assetID string, chatIDs []string) ([]map[string]any, error) {
	query := `
		SELECT occurrence.*
		FROM image_occurrences AS occurrence
		JOIN image_assets AS asset ON asset.asset_id = occurrence.asset_id
		WHERE occurrence.status = 'active' AND asset.status = 'active' AND occurrence.asset_id = ?
	`
	params := make([]any, 0, 4)
	params = append(params, assetID)
	if chatIDs != nil {
		tokens := make([]string, 0, len(chatIDs))
		seen := make(map[string]struct{}, len(chatIDs))
		for _, item := range chatIDs {
			token := strings.TrimSpace(item)
			if token == "" {
				continue
			}
			if _, ok := seen[token]; ok {
				continue
			}
			seen[token] = struct{}{}
			tokens = append(tokens, token)
		}
		clauses := []string{"occurrence.scope_type = 'global'"}
		if len(tokens) > 0 {
			for start := 0; start < len(tokens); start += imageSQLBatchSize {
				end := start + imageSQLBatchSize
				if end > len(tokens) {
					end = len(tokens)
				}
				chunk := tokens[start:end]
				clauses = append(clauses, fmt.Sprintf(
					"(occurrence.scope_type = 'chat' AND occurrence.chat_id IN (%s))",
					imageSQLPlaceholders(len(chunk))))
				for _, token := range chunk {
					params = append(params, token)
				}
			}
		}
		query += " AND (" + strings.Join(clauses, " OR ") + ")"
	}
	query += " ORDER BY COALESCE(occurrence.occurred_at, occurrence.created_at) DESC"
	rows, err := r.metadataStore.Query(query, params...)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return []map[string]any{}, nil
	}
	return rows, nil
}

func (r *ImageMemoryRuntime) batchGetImageAssets(assetIDs []string) (map[string]map[string]any, error) {
	result := make(map[string]map[string]any, len(assetIDs))
	unique := make([]string, 0, len(assetIDs))
	seen := make(map[string]struct{}, len(assetIDs))
	for _, id := range assetIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return result, nil
	}
	for start := 0; start < len(unique); start += imageSQLBatchSize {
		end := start + imageSQLBatchSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		args := make([]any, len(chunk))
		for idx, id := range chunk {
			args[idx] = id
		}
		rows, err := r.metadataStore.Query(
			"SELECT * FROM image_assets WHERE asset_id IN ("+imageSQLPlaceholders(len(chunk))+")",
			args...,
		)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[rowString(row, "asset_id")] = row
		}
	}
	return result, nil
}

func (r *ImageMemoryRuntime) batchListImageMemoryLinks(occurrenceIDs []string) ([]map[string]any, error) {
	if len(occurrenceIDs) == 0 {
		return []map[string]any{}, nil
	}
	if len(occurrenceIDs) <= imageSQLBatchSize {
		return r.metadataStore.ListImageMemoryLinks(occurrenceIDs)
	}
	out := make([]map[string]any, 0)
	for start := 0; start < len(occurrenceIDs); start += imageSQLBatchSize {
		end := start + imageSQLBatchSize
		if end > len(occurrenceIDs) {
			end = len(occurrenceIDs)
		}
		chunk, err := r.metadataStore.ListImageMemoryLinks(occurrenceIDs[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}

func (r *ImageMemoryRuntime) batchListImageObservations(occurrenceIDs []string) ([]map[string]any, error) {
	if len(occurrenceIDs) == 0 {
		return []map[string]any{}, nil
	}
	if len(occurrenceIDs) <= imageSQLBatchSize {
		return r.metadataStore.ListImageObservations(occurrenceIDs)
	}
	out := make([]map[string]any, 0)
	for start := 0; start < len(occurrenceIDs); start += imageSQLBatchSize {
		end := start + imageSQLBatchSize
		if end > len(occurrenceIDs) {
			end = len(occurrenceIDs)
		}
		chunk, err := r.metadataStore.ListImageObservations(occurrenceIDs[start:end])
		if err != nil {
			return nil, err
		}
		out = append(out, chunk...)
	}
	sort.SliceStable(out, func(left, right int) bool {
		return rowFloat64(out[left], "created_at") < rowFloat64(out[right], "created_at")
	})
	return out, nil
}

func (r *ImageMemoryRuntime) batchTargetContents(links []map[string]any) (map[[2]string]map[string]any, error) {
	result := make(map[[2]string]map[string]any, len(links))
	if len(links) == 0 {
		return result, nil
	}
	byType := make(map[string][]string, 4)
	seen := make(map[[2]string]struct{}, len(links))
	for _, link := range links {
		targetType := rowString(link, "target_type")
		targetID := rowString(link, "target_id")
		key := [2]string{targetType, targetID}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		byType[targetType] = append(byType[targetType], targetID)
	}
	for targetType, ids := range byType {
		var queryPrefix string
		var querySuffix string
		switch targetType {
		case "paragraph":
			queryPrefix = "SELECT hash AS id, content FROM paragraphs WHERE hash IN ("
			querySuffix = ") AND is_deleted=0"
		case "entity":
			queryPrefix = "SELECT hash AS id, name AS content FROM entities WHERE hash IN ("
			querySuffix = ") AND is_deleted=0"
		case "relation":
			queryPrefix = "SELECT hash AS id, subject || ' ' || predicate || ' ' || object AS content FROM relations WHERE hash IN ("
			querySuffix = ") AND is_inactive=0"
		case "episode":
			queryPrefix = "SELECT episode_id AS id, summary AS content FROM episodes WHERE episode_id IN ("
			querySuffix = ")"
		default:
			continue
		}
		for start := 0; start < len(ids); start += imageSQLBatchSize {
			end := start + imageSQLBatchSize
			if end > len(ids) {
				end = len(ids)
			}
			chunk := ids[start:end]
			args := make([]any, len(chunk))
			for idx, id := range chunk {
				args[idx] = id
			}
			rows, err := r.metadataStore.Query(queryPrefix+imageSQLPlaceholders(len(chunk))+querySuffix, args...)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				id := rowString(row, "id")
				result[[2]string{targetType, id}] = map[string]any{
					"target_type": targetType,
					"target_id":   id,
					"content":     pythonStr(row["content"]),
				}
			}
		}
	}
	return result, nil
}

// LinkRequest 对齐 Python link 的关键字参数
type LinkRequest struct {
	OccurrenceID string
	TargetType   string
	TargetID     string
	LinkKind     string
	Evidence     map[string]any
}

// Link 对齐 Python link，校验目标后写入图片记忆关联
func (r *ImageMemoryRuntime) Link(request LinkRequest) (map[string]any, error) {
	occurrence, err := r.metadataStore.GetImageOccurrence(request.OccurrenceID)
	if err != nil {
		return nil, err
	}
	if occurrence == nil {
		return nil, validationErrorf("图片出现记录不存在")
	}
	content, err := r.targetContent(request.TargetType, request.TargetID)
	if err != nil {
		return nil, err
	}
	if content == nil {
		return nil, validationErrorf("关联目标不存在或已失效")
	}
	var link map[string]any
	err = r.metadataStore.Transaction(true, func(tx *storage.Tx) error {
		created, upsertErr := r.metadataStore.UpsertImageMemoryLink(storage.ImageMemoryLinkInput{
			OccurrenceID: request.OccurrenceID,
			TargetType:   request.TargetType,
			TargetID:     request.TargetID,
			LinkKind:     request.LinkKind,
			Evidence:     request.Evidence,
			Conn:         tx.Conn(),
		})
		link = created
		return upsertErr
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": true, "link": link}, nil
}

// AddObservation 对齐 Python add_observation，在事务内写入图片认知
func (r *ImageMemoryRuntime) AddObservation(input storage.ImageObservationInput) (map[string]any, error) {
	var observation map[string]any
	err := r.metadataStore.Transaction(true, func(tx *storage.Tx) error {
		input.Conn = tx.Conn()
		created, addErr := r.metadataStore.AddImageObservation(input)
		observation = created
		return addErr
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": true, "observation": observation}, nil
}

// Unlink 对齐 Python unlink，失效单条图片记忆关联
func (r *ImageMemoryRuntime) Unlink(linkID string) (map[string]any, error) {
	invalidated := 0
	err := r.metadataStore.Transaction(true, func(tx *storage.Tx) error {
		count, invalidateErr := r.metadataStore.InvalidateImageMemoryLink(linkID, tx.Conn())
		invalidated = count
		return invalidateErr
	})
	if err != nil {
		return nil, err
	}
	errorText := ""
	if invalidated != 1 {
		errorText = "图片记忆关联不存在或已失效"
	}
	return map[string]any{
		"success":     invalidated == 1,
		"invalidated": invalidated,
		"error":       errorText,
	}, nil
}
