package webuiapi

import (
	"os"
	"sort"
	"strings"
)

// 对齐 MaiBot reasoning_process.py 的 JARGON_UPDATE_STAGE_ORDER 与 _group_jargon_learning_update_records

var jargonUpdateStageOrder = map[string]int{
	"with_context": 0,
	"content_only": 1,
	"compare":      2,
}

type jargonGroupScratch struct {
	record         *reasoningPromptFile
	jargonName     string
	inferenceStage string
}

func isLegacyJargonLearningUpdateFile(path string) bool {
	return isLegacyJargonLearningUpdateFileWithInfo(path, nil)
}

func isLegacyJargonLearningUpdateFileWithInfo(path string, info os.FileInfo) bool {
	key, hasKey := makeReasoningFileCacheKey(path, info)
	if hasKey {
		if cached, ok := reasoningMetaCache.get(key); ok && cached.legacyChecked {
			return cached.isLegacyJargon
		}
	}
	text, ok := readFileHead(path, 2048)
	if !ok {
		return false
	}
	isLegacy := strings.Contains(text, `"record_type"`) && strings.Contains(text, `"jargon_learning_update"`)
	if hasKey {
		reasoningMetaCache.update(key, func(dst *reasoningCachedMeta) {
			dst.legacyChecked = true
			dst.isLegacyJargon = isLegacy
		})
	}
	return isLegacy
}

func extractJargonLearningUpdateInfo(payload map[string]any) (string, string) {
	request, _ := payload["request"].(map[string]any)
	if request == nil {
		return "", ""
	}
	selectionReason := stringValue(request["selection_reason"])
	jargonName := ""
	inferenceStage := ""
	for _, rawLine := range strings.Split(selectionReason, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "词条:") {
			jargonName = strings.TrimSpace(strings.TrimPrefix(line, "词条:"))
			continue
		}
		if strings.HasPrefix(line, "推断阶段:") {
			inferenceStage = strings.TrimSpace(strings.TrimPrefix(line, "推断阶段:"))
		}
	}
	return jargonName, inferenceStage
}

func groupJargonLearningUpdateRecords(root string, records []*reasoningPromptFile) []*reasoningPromptFile {
	if len(records) == 0 {
		return records
	}
	prepared := make([]jargonGroupScratch, 0, len(records))
	for _, record := range records {
		if record.Stage != "jargon_learning_update" || record.JSONPath == nil {
			prepared = append(prepared, jargonGroupScratch{record: record})
			continue
		}
		jsonPath, info, ok := resolveReasoningRecordPathInfo(root, record.JSONPath, ".json")
		if !ok {
			prepared = append(prepared, jargonGroupScratch{record: record})
			continue
		}
		meta, _, ok := loadReasoningJSONCachedMeta(jsonPath, info, "jargon_learning_update", true)
		if !ok || meta.jargonName == "" {
			prepared = append(prepared, jargonGroupScratch{record: record})
			continue
		}
		clone := *record
		clone.DisplayTitle = stringPointer(meta.jargonName)
		prepared = append(prepared, jargonGroupScratch{
			record:         &clone,
			jargonName:     meta.jargonName,
			inferenceStage: meta.jargonStage,
		})
	}

	grouped := make([]*reasoningPromptFile, 0, len(prepared))
	pending := map[string][]jargonGroupScratch{}

	flushGroup := func(key string) {
		group := pending[key]
		delete(pending, key)
		if len(group) == 0 {
			return
		}
		sort.SliceStable(group, func(i, j int) bool {
			left := jargonUpdateStageOrder[group[i].inferenceStage]
			right := jargonUpdateStageOrder[group[j].inferenceStage]
			if left != right {
				return left < right
			}
			return group[i].record.ModifiedAt < group[j].record.ModifiedAt
		})
		base := *group[len(group)-1].record
		related := make([]string, 0, len(group))
		var totalSize int64
		maxModified := base.ModifiedAt
		var maxTimestamp int64
		for _, item := range group {
			if item.record.JSONPath != nil {
				related = append(related, *item.record.JSONPath)
			}
			totalSize += item.record.Size
			if item.record.ModifiedAt > maxModified {
				maxModified = item.record.ModifiedAt
			}
			if item.record.Timestamp != nil && *item.record.Timestamp > maxTimestamp {
				maxTimestamp = *item.record.Timestamp
			}
		}
		base.RelatedJSONPaths = related
		base.Size = totalSize
		base.ModifiedAt = maxModified
		if maxTimestamp > 0 {
			base.Timestamp = &maxTimestamp
		}
		if base.DisplayTitle != nil {
			base.ActionPreview = stringPointer(*base.DisplayTitle)
		}
		grouped = append(grouped, &base)
	}

	sort.SliceStable(prepared, func(i, j int) bool {
		return prepared[i].record.ModifiedAt < prepared[j].record.ModifiedAt
	})
	for _, item := range prepared {
		if item.jargonName == "" {
			grouped = append(grouped, item.record)
			continue
		}
		key := item.record.SessionID + reasoningCacheSeparator + item.jargonName
		group := pending[key]
		if len(group) > 0 {
			firstModified := group[0].record.ModifiedAt
			stageNames := map[string]struct{}{}
			for _, existing := range group {
				stageNames[existing.inferenceStage] = struct{}{}
			}
			if abs(item.record.ModifiedAt-firstModified) > 120 ||
				(item.inferenceStage != "" && containsKey(stageNames, item.inferenceStage)) ||
				containsKey(stageNames, "compare") {
				flushGroup(key)
			}
		}
		pending[key] = append(pending[key], item)
	}
	for key := range pending {
		flushGroup(key)
	}
	sortReasoningRecords(grouped)
	return grouped
}

func containsKey(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
