package webuiapi

import (
	"os"
	"strconv"
	"strings"
)

// replyRequestStages 超级创意请求阶段沿用 Replyer 的请求预览
var replyRequestStages = map[string]struct{}{"replyer": {}, "maisaka.replyer": {}, "replyer_creative": {}}

// replyOutputStages 所有产出最终回复正文的阶段
var replyOutputStages = map[string]struct{}{"replyer": {}, "maisaka.replyer": {}, "replyer_creative": {}, "replyer_translation": {}}

func isReplyRequestStage(stage string) bool {
	_, ok := replyRequestStages[stage]
	return ok
}

func isReplyOutputStage(stage string) bool {
	_, ok := replyOutputStages[stage]
	return ok
}

// 本文件对齐 ../MaiBot/src/webui/routers/reasoning_process.py 的记录归属与搜索过滤
func hydrateReasoningRecord(root string, record *reasoningPromptFile, includePreviews, includeActionPreview, includeOutputPreview bool) *reasoningPromptFile {
	stage := record.Stage
	extractAction := includeActionPreview && (stage == "jargon_learning_update" || stage == "planner")
	extractOutput := includeOutputPreview && (isReplyOutputStage(stage) || stage == "expression_selector")
	extractError := stage == "llm_error"
	needFull := includePreviews || extractAction || extractOutput || extractError
	jsonPath, jsonInfo, hasJSON := resolveReasoningRecordPathInfo(root, record.JSONPath, ".json")
	if hasJSON {
		if needFull {
			meta, fullOutput, _ := loadReasoningJSONCachedMeta(jsonPath, jsonInfo, stage, true)
			applyReasoningCachedMetadata(record, meta)
			switch {
			case extractError:
				if meta.llmErrorTitle != "" {
					record.DisplayTitle = stringPointer(meta.llmErrorTitle)
				}
			case stage == "expression_selector":
				if meta.hasSelectedExprs {
					record.SelectedExpressions = meta.selectedExprs
					if len(meta.selectedExprs) > 0 {
						labels := make([]string, 0, len(meta.selectedExprs))
						for _, pair := range meta.selectedExprs {
							labels = append(labels, pair.Situation+" → "+pair.Style)
						}
						record.OutputPreview = stringPointer(strings.Join(labels, "；"))
					} else {
						record.OutputPreview = stringPointer("未选择表达")
					}
				} else {
					record.OutputPreview = stringPointer("无法从记录还原已选表达")
				}
			case isReplyOutputStage(stage) && (includePreviews || extractOutput):
				if meta.outputPreview != "" {
					record.OutputPreview = stringPointer(meta.outputPreview)
				}
				if !meta.outputTextTruncated || fullOutput != "" {
					record.hydratedOutput = fullOutput
					record.hasHydratedOutput = true
				}
			case stage == "planner" || meta.isJargonPreview:
				if record.DisplayTitle == nil && meta.actionPreview != "" {
					record.ActionPreview = stringPointer(meta.actionPreview)
				}
			}
		} else {
			if meta, _, ok := loadReasoningJSONCachedMeta(jsonPath, jsonInfo, stage, false); ok {
				applyReasoningCachedMetadata(record, meta)
			}
		}
	}
	metadataMissing := record.ModelName == nil || record.DurationMS == nil
	previewMissing := (includePreviews || extractOutput) && isReplyOutputStage(stage) && record.OutputPreview == nil
	if textPath, textInfo, ok := resolveReasoningRecordPathInfo(root, record.TextPath, ".txt"); ok && (metadataMissing || previewMissing) {
		isReply := isReplyOutputStage(stage)
		if meta, fullOutput, loaded := loadReasoningTextCachedMeta(textPath, textInfo, isReply); loaded {
			applyReasoningCachedMetadata(record, meta)
			if isReply && record.OutputPreview == nil && meta.outputPreview != "" {
				record.OutputPreview = stringPointer(meta.outputPreview)
			}
			if isReply && !hasJSON && !record.hasHydratedOutput && (!meta.outputTextTruncated || fullOutput != "") {
				record.hydratedOutput = fullOutput
				record.hasHydratedOutput = true
			}
		}
		metadataMissing = record.ModelName == nil || record.DurationMS == nil
	}
	if htmlPath, htmlInfo, ok := resolveReasoningRecordPathInfo(root, record.HTMLPath, ".html"); ok && metadataMissing {
		if meta, loaded := loadReasoningHTMLCachedMeta(htmlPath, htmlInfo); loaded {
			applyReasoningCachedMetadata(record, meta)
		}
	}
	return record
}

func hydrateReasoningRecords(root string, records []*reasoningPromptFile, includePreviews, includeActionPreview, includeOutputPreview bool) []*reasoningPromptFile {
	result := make([]*reasoningPromptFile, 0, len(records))
	for _, record := range records {
		result = append(result, hydrateReasoningRecord(root, record, includePreviews, includeActionPreview, includeOutputPreview))
	}
	return result
}

func deduplicateReplyerRecords(items []*reasoningPromptFile) []*reasoningPromptFile {
	result := []*reasoningPromptFile{}
	seen := map[string][]int{}
	for _, item := range items {
		if !isReplyOutputStage(item.Stage) || item.OutputPreview == nil || *item.OutputPreview == "" {
			result = append(result, item)
			continue
		}
		key := item.SessionID + reasoningCacheSeparator + strings.TrimSpace(*item.OutputPreview)
		existingIndex := -1
		for _, index := range seen[key] {
			if duplicateReplyerRecordTimeClose(result[index], item) {
				existingIndex = index
				break
			}
		}
		if existingIndex < 0 {
			seen[key] = append(seen[key], len(result))
			result = append(result, item)
			continue
		}
		if shouldReplaceDuplicateReplyerRecord(result[existingIndex], item) {
			result[existingIndex] = item
		}
	}
	return result
}

func duplicateReplyerRecordTimeClose(left, right *reasoningPromptFile) bool {
	if left.Timestamp != nil && right.Timestamp != nil {
		diff := *left.Timestamp - *right.Timestamp
		if diff < 0 {
			diff = -diff
		}
		return diff <= 10_000
	}
	diff := left.ModifiedAt - right.ModifiedAt
	if diff < 0 {
		diff = -diff
	}
	return diff <= 10
}

func shouldReplaceDuplicateReplyerRecord(existing, candidate *reasoningPromptFile) bool {
	if existing.ModelName != nil && candidate.ModelName == nil {
		return false
	}
	if candidate.ModelName != nil && existing.ModelName == nil {
		return true
	}
	if existing.DurationMS != nil && candidate.DurationMS == nil {
		return false
	}
	if candidate.DurationMS != nil && existing.DurationMS == nil {
		return true
	}
	return candidate.ModifiedAt > existing.ModifiedAt
}

func matchesReasoningSearch(root string, item *reasoningPromptFile, search string) bool {
	values := []string{item.Stage, item.SessionID, item.Stem}
	if item.SessionDisplayName != nil {
		values = append(values, *item.SessionDisplayName)
	}
	if item.ResolvedSessionID != nil {
		values = append(values, *item.ResolvedSessionID)
	}
	if item.OutputPreview != nil {
		values = append(values, *item.OutputPreview)
	}
	if item.ActionPreview != nil {
		values = append(values, *item.ActionPreview)
	}
	if item.DisplayTitle != nil {
		values = append(values, *item.DisplayTitle)
	}
	if item.ModelName != nil {
		values = append(values, *item.ModelName)
	}
	if item.DurationMS != nil {
		values = append(values, strconv.FormatFloat(*item.DurationMS, 'f', -1, 64))
	}
	for _, value := range []*int64{item.PromptTokens, item.CompletionTokens, item.TotalTokens} {
		if value != nil {
			values = append(values, strconv.FormatInt(*value, 10))
		}
	}
	for _, value := range values {
		if strings.Contains(strings.ToLower(value), search) {
			return true
		}
	}
	return replyerOutputMatchesSearch(root, item, search)
}

func replyerOutputMatchesSearch(root string, item *reasoningPromptFile, search string) bool {
	if !isReplyOutputStage(item.Stage) {
		return false
	}
	if item.hasHydratedOutput {
		return item.hydratedOutput != "" && strings.Contains(strings.ToLower(item.hydratedOutput), search)
	}
	relative := ""
	if item.JSONPath != nil && *item.JSONPath != "" {
		relative = *item.JSONPath
	} else if item.TextPath != nil && *item.TextPath != "" {
		relative = *item.TextPath
	}
	if relative == "" {
		return false
	}
	var output string
	if strings.HasSuffix(strings.ToLower(relative), ".json") {
		if path, ok := resolveReasoningRecordPath(root, &relative, ".json"); ok {
			if payload, ok := readJSONMap(path); ok {
				output = extractOutputTextFromJSONPayload(payload)
			}
		}
	} else {
		if path, ok := resolveReasoningRecordPath(root, &relative, ".txt"); ok {
			if content, err := os.ReadFile(path); err == nil {
				if text := extractOutputTextFromContent(string(content)); text != "" {
					output = text
				}
			}
		}
	}
	return output != "" && strings.Contains(strings.ToLower(output), search)
}

func matchesReasoningAction(item *reasoningPromptFile, action string) bool {
	if item.ActionPreview == nil {
		return false
	}
	preview := strings.TrimSpace(*item.ActionPreview)
	for _, prefix := range []string{"动作：", "动作:"} {
		if strings.HasPrefix(preview, prefix) {
			preview = strings.TrimSpace(strings.TrimPrefix(preview, prefix))
			break
		}
	}
	return strings.Contains(strings.ToLower(preview), action)
}
