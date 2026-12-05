package native

// 检索调优管理器所需的知识库读取、模型生成与检索评估适配器

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"MaiGo/internal/A_memorix/core/retrieval"
	"MaiGo/internal/A_memorix/core/utils"
)

// tuningQuerySetAdapter 把 metadataStore 适配为检索调优数据源
type tuningQuerySetAdapter struct {
	runtime *Runtime
}

// GetAllTriples 读取全量三元组用于构建调优测试集
func (a *tuningQuerySetAdapter) GetAllTriples() ([]utils.RetrievalTuningTriple, error) {
	if a.runtime == nil || a.runtime.metadataStore == nil {
		return nil, fmt.Errorf("metadata_store_unavailable")
	}
	triples, err := a.runtime.metadataStore.GetAllTriples()
	if err != nil {
		return nil, err
	}
	out := make([]utils.RetrievalTuningTriple, 0, len(triples))
	for _, item := range triples {
		out = append(out, utils.RetrievalTuningTriple{
			Subject:   item.Subject,
			Predicate: item.Predicate,
			Object:    item.Object,
			Hash:      item.Hash,
		})
	}
	return out, nil
}

// GetParagraphsByRelation 读取指定关系支撑的段落列表
func (a *tuningQuerySetAdapter) GetParagraphsByRelation(relationHash string) ([]map[string]any, error) {
	if a.runtime == nil || a.runtime.metadataStore == nil {
		return nil, fmt.Errorf("metadata_store_unavailable")
	}
	return a.runtime.metadataStore.GetParagraphsByRelation(relationHash)
}

// tuningLLMAdapter 把宿主文本生成网关适配为检索调优 LLM 端口
type tuningLLMAdapter struct {
	runtime *Runtime
}

// Generate 对齐 _select_llm_model + _llm_call_text(use_fast_model=False)
func (a *tuningLLMAdapter) Generate(ctx context.Context, requestType string, prompt string) (string, error) {
	if a.runtime == nil || a.runtime.llmGateway == nil {
		return "", fmt.Errorf("llm_api unavailable")
	}
	resolved, err := a.selectModel()
	if err != nil {
		return "", err
	}
	return a.generateWithModel(ctx, resolved, requestType, prompt)
}

// GenerateFast 对齐 _llm_call_text(use_fast_model=True)
func (a *tuningLLMAdapter) GenerateFast(ctx context.Context, requestType string, prompt string) (string, error) {
	if a.runtime == nil || a.runtime.llmGateway == nil {
		return "", fmt.Errorf("llm_api unavailable")
	}
	tasks := a.runtime.llmGateway.GetAvailableModels()
	resolved, err := utils.ResolveFastTextGenerationModel(tasks)
	if err == nil {
		return a.generateWithModel(ctx, resolved, requestType, prompt)
	}
	return a.Generate(ctx, requestType, prompt)
}

func (a *tuningLLMAdapter) selectModel() (utils.ResolvedLLMModel, error) {
	available := utils.GetTextGenerationModelTasks(a.runtime.llmGateway.GetAvailableModels(), false)
	if len(available) == 0 {
		return utils.ResolvedLLMModel{}, utils.ErrNoTextGenerationModel
	}
	if a.runtime.kernel != nil {
		if rawSelector, ok := a.runtime.kernel.Cfg("advanced.extraction_model", "auto").(string); ok {
			selector := strings.TrimSpace(rawSelector)
			if selector != "" && !strings.EqualFold(selector, "auto") {
				if taskName, taskConfig, selectedModel, matched := utils.ResolveTextGenerationModelSelector(available, selector); matched {
					return utils.ResolvedLLMModel{
						TaskName:          taskName,
						TaskConfig:        taskConfig,
						SelectedModelName: selectedModel,
					}, nil
				}
				if a.runtime.logger != nil {
					a.runtime.logger.Warning(fmt.Sprintf("advanced.extraction_model=%q 不可用于文本生成，已回退自动选择", selector))
				}
			}
		}
	}
	taskName, taskConfig, ok := utils.PickTextGenerationTask(available, []string{"memory", "utils", "planner", "tool_use", "replyer"})
	if !ok {
		return utils.ResolvedLLMModel{}, utils.ErrNoTextGenerationModel
	}
	return utils.ResolvedLLMModel{TaskName: taskName, TaskConfig: taskConfig}, nil
}

func (a *tuningLLMAdapter) generateWithModel(ctx context.Context, resolved utils.ResolvedLLMModel, requestType string, prompt string) (string, error) {
	var temperature *float64
	if resolved.TaskConfig.Temperature > 0 {
		value := resolved.TaskConfig.Temperature
		temperature = &value
	}
	var maxTokens *int
	if resolved.TaskConfig.MaxTokens > 0 {
		value := resolved.TaskConfig.MaxTokens
		maxTokens = &value
	}
	result := utils.GenerateWithResolvedModel(ctx, a.runtime.llmGateway, resolved, requestType, prompt, temperature, maxTokens, a.runtime.logger)
	if !result.Success {
		msg := strings.TrimSpace(result.Error)
		if msg == "" {
			msg = "llm_generation_failed"
		}
		return "", errors.New(msg)
	}
	return result.Completion, nil
}

// tuningEvaluatorAdapter 在临时搜索运行时上执行检索调优评估，对齐 _evaluate_profile
type tuningEvaluatorAdapter struct {
	runtime *Runtime
}

// EvaluateRetrievalProfile 对给定参数快照构建评估运行时并统计各分类指标
func (a *tuningEvaluatorAdapter) EvaluateRetrievalProfile(ctx context.Context, request utils.RetrievalTuningEvaluationRequest) (utils.RetrievalTuningEvaluationResult, error) {
	if a.runtime == nil || a.runtime.kernel == nil {
		return utils.RetrievalTuningEvaluationResult{}, fmt.Errorf("检索运行时未初始化")
	}
	normalized := utils.NormalizeRetrievalProfile(request.Profile, nil)
	mode := strings.ToLower(strings.TrimSpace(request.EvaluationMode))
	if mode != "stable" && mode != "online_like" {
		mode = "stable"
	}

	evalTopK := tuningClampInt(request.TopKEval, 20, 1, 1000)
	profileTopKFinal := tuningClampInt(tuningNestedValue(normalized, "retrieval.top_k_final", evalTopK), evalTopK, 1, 512)
	requestTopK := evalTopK
	if profileTopKFinal < requestTopK {
		requestTopK = profileTopKFinal
	}
	evalTimeoutS := request.QueryTimeoutSeconds
	if evalTimeoutS <= 0 {
		evalTimeoutS = 8.0
	}
	if evalTimeoutS < 0.01 {
		evalTimeoutS = 0.01
	}
	if evalTimeoutS > 120.0 {
		evalTimeoutS = 120.0
	}

	baseCfg, err := a.runtime.buildRuntimeConfig()
	if err != nil {
		return utils.RetrievalTuningEvaluationResult{}, err
	}
	stableCfg := utils.BuildRetrievalTuningStableConfig(baseCfg, normalized, mode)
	runtimeCfg := a.runtime.enrichSearchRuntimeConfig(stableCfg)
	bundle, err := a.runtime.buildSearchRuntimeForOwner(runtimeCfg, "retrieval_tuning", "[RetrievalTuning]")
	if err != nil {
		return utils.RetrievalTuningEvaluationResult{}, err
	}
	retriever, _ := bundle.Retriever.(*retrieval.DualPathRetriever)
	if !bundle.Ready || retriever == nil {
		errMsg := strings.TrimSpace(bundle.Error)
		if errMsg == "" {
			errMsg = "runtime_not_ready"
		}
		return utils.RetrievalTuningEvaluationResult{
			Metrics: map[string]any{
				"total_text_cases":      0,
				"precision_at_1":        0.0,
				"precision_at_3":        0.0,
				"mrr":                   0.0,
				"recall_at_k":           0.0,
				"spo_relation_hit_rate": 0.0,
				"empty_rate":            1.0,
				"avg_elapsed_ms":        0.0,
				"category":              map[string]any{},
				"evaluation_mode":       mode,
				"error":                 errMsg,
			},
			AvgElapsedMS:   0.0,
			FailureSummary: map[string]any{"reason": errMsg},
		}, nil
	}

	var thresholdFilter retrieval.SearchThresholdFilter
	if tf, ok := bundle.ThresholdFilter.(*retrieval.DynamicThresholdFilter); ok && tf != nil {
		thresholdFilter = tf
	}

	var (
		textTotal    int
		hit1         int
		hit3         int
		hitK         int
		mrrSum       float64
		emptyCount   int
		timeoutCount int
		elapsedTotal float64
		textFailed   = make([]string, 0)

		spoTotal  int
		spoHit    int
		spoFailed = make([]string, 0)

		categoryStats    = map[string]map[string]any{}
		failedPredicates = map[string]int{}
	)

	useThreshold := true
	enablePPR := false
	if mode != "stable" {
		enablePPR = tuningBoolValue(tuningNestedValue(normalized, "retrieval.enable_ppr", true), true)
	}

	for _, c := range request.Cases {
		if c == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return utils.RetrievalTuningEvaluationResult{}, err
		}
		cat := c.Category
		if !utils.IsRetrievalTuningCategory(cat) {
			continue
		}
		catRow, exists := categoryStats[cat]
		if !exists {
			catRow = map[string]any{
				"total":    0,
				"hit":      0,
				"hit_at_1": 0,
				"hit_at_3": 0,
				"empty":    0,
			}
			categoryStats[cat] = catRow
		}
		catRow["total"] = catRow["total"].(int) + 1

		if cat == utils.RetrievalTuningCategorySPORelation {
			spoTotal++
			spo := c.ExpectedSPO
			var rows []map[string]any
			if a.runtime.metadataStore != nil && spo != nil {
				rows, _ = a.runtime.metadataStore.GetRelations(spo["subject"], spo["predicate"], spo["object"], false)
			}
			expectedHash := ""
			if len(c.ExpectedHashes) > 0 {
				expectedHash = c.ExpectedHashes[0]
			}
			matched := false
			for _, row := range rows {
				if row == nil {
					continue
				}
				if expectedHash == "" {
					matched = true
					break
				}
				if tuningStringValue(row["hash"]) == expectedHash {
					matched = true
					break
				}
			}
			if matched {
				spoHit++
				catRow["hit"] = catRow["hit"].(int) + 1
				catRow["hit_at_1"] = catRow["hit_at_1"].(int) + 1
				catRow["hit_at_3"] = catRow["hit_at_3"].(int) + 1
			} else {
				spoFailed = append(spoFailed, c.CaseID)
				pred := strings.TrimSpace(spo["predicate"])
				if pred == "" {
					pred = "__empty__"
				}
				failedPredicates[pred]++
			}
			continue
		}

		textTotal++
		topKCopy := requestTopK
		useThreshCopy := useThreshold
		enablePPRCopy := enablePPR
		req := retrieval.SearchExecutionRequest{
			Caller:       "retrieval_tuning",
			QueryType:    "search",
			Query:        strings.TrimSpace(c.Query),
			TopK:         &topKCopy,
			UseThreshold: &useThreshCopy,
			EnablePPR:    &enablePPRCopy,
		}
		qCtx, cancel := context.WithTimeout(ctx, time.Duration(evalTimeoutS*float64(time.Second)))
		execRes := retrieval.ExecuteSearch(qCtx, retriever, thresholdFilter, runtimeCfg, req, false)
		timedOut := !execRes.Success && errors.Is(qCtx.Err(), context.DeadlineExceeded)
		cancel()

		if ctx.Err() != nil {
			return utils.RetrievalTuningEvaluationResult{}, ctx.Err()
		}

		casePred := "__unknown__"
		if c.Metadata != nil {
			if rawPred := strings.TrimSpace(tuningStringValue(c.Metadata["predicate"])); rawPred != "" {
				casePred = rawPred
			}
		}

		if timedOut {
			timeoutCount++
			emptyCount++
			catRow["empty"] = catRow["empty"].(int) + 1
			textFailed = append(textFailed, c.CaseID)
			failedPredicates[casePred]++
			continue
		}

		elapsedTotal += execRes.ElapsedMS
		if !execRes.Success {
			emptyCount++
			catRow["empty"] = catRow["empty"].(int) + 1
			textFailed = append(textFailed, c.CaseID)
			failedPredicates[casePred]++
			continue
		}

		hashes := make([]string, 0, len(execRes.Results))
		for _, item := range execRes.Results {
			hashes = append(hashes, item.HashValue)
		}
		if len(hashes) == 0 {
			emptyCount++
			catRow["empty"] = catRow["empty"].(int) + 1
		}

		expectedSet := make(map[string]struct{}, len(c.ExpectedHashes))
		for _, h := range c.ExpectedHashes {
			expectedSet[h] = struct{}{}
		}
		rank := 0
		for idx, hv := range hashes {
			if hv == "" {
				continue
			}
			if _, ok := expectedSet[hv]; ok {
				rank = idx + 1
				break
			}
		}

		if rank > 0 {
			catRow["hit"] = catRow["hit"].(int) + 1
			hitK++
			if rank <= 1 {
				hit1++
				catRow["hit_at_1"] = catRow["hit_at_1"].(int) + 1
			}
			if rank <= 3 {
				hit3++
				catRow["hit_at_3"] = catRow["hit_at_3"].(int) + 1
			}
			mrrSum += 1.0 / float64(rank)
		} else {
			textFailed = append(textFailed, c.CaseID)
			failedPredicates[casePred]++
		}
	}

	var p1, p3, recall, mrr, spoRate, avgElapsed float64
	emptyRate := 1.0
	if textTotal > 0 {
		p1 = float64(hit1) / float64(textTotal)
		p3 = float64(hit3) / float64(textTotal)
		recall = float64(hitK) / float64(textTotal)
		mrr = mrrSum / float64(textTotal)
		emptyRate = float64(emptyCount) / float64(textTotal)
		avgElapsed = elapsedTotal / float64(textTotal)
	}
	if spoTotal > 0 {
		spoRate = float64(spoHit) / float64(spoTotal)
	}

	metrics := map[string]any{
		"total_text_cases":      textTotal,
		"precision_at_1":        tuningRound(p1, 6),
		"precision_at_3":        tuningRound(p3, 6),
		"mrr":                   tuningRound(mrr, 6),
		"recall_at_k":           tuningRound(recall, 6),
		"spo_relation_hit_rate": tuningRound(spoRate, 6),
		"empty_rate":            tuningRound(emptyRate, 6),
		"timeout_count":         timeoutCount,
		"avg_elapsed_ms":        tuningRound(avgElapsed, 3),
		"category":              categoryStats,
		"evaluation_mode":       mode,
	}
	metrics["category_floor_penalty"] = tuningRound(utils.RetrievalTuningCategoryFloorPenalty(metrics, request.Objective), 6)

	failedCaseIDs := make([]string, 0, min(50, len(textFailed))+min(50, len(spoFailed)))
	failedCaseIDs = append(failedCaseIDs, textFailed[:min(50, len(textFailed))]...)
	failedCaseIDs = append(failedCaseIDs, spoFailed[:min(50, len(spoFailed))]...)

	failedByCategory := make(map[string]int, len(categoryStats))
	for k, row := range categoryStats {
		failedByCategory[k] = row["total"].(int) - row["hit"].(int)
	}

	type predCount struct {
		key   string
		count int
	}
	sortedPreds := make([]predCount, 0, len(failedPredicates))
	for k, cnt := range failedPredicates {
		if k != "" {
			sortedPreds = append(sortedPreds, predCount{key: k, count: cnt})
		}
	}
	sort.Slice(sortedPreds, func(i, j int) bool {
		if sortedPreds[i].count != sortedPreds[j].count {
			return sortedPreds[i].count > sortedPreds[j].count
		}
		return sortedPreds[i].key < sortedPreds[j].key
	})
	if len(sortedPreds) > 5 {
		sortedPreds = sortedPreds[:5]
	}
	topFailedPreds := make([]map[string]any, 0, len(sortedPreds))
	for _, item := range sortedPreds {
		topFailedPreds = append(topFailedPreds, map[string]any{
			"predicate": item.key,
			"count":     item.count,
		})
	}

	failureSummary := map[string]any{
		"text_failed_count":     len(textFailed),
		"spo_failed_count":      len(spoFailed),
		"failed_case_ids":       failedCaseIDs,
		"failed_by_category":    failedByCategory,
		"top_failed_predicates": topFailedPreds,
		"query_timeout_seconds": evalTimeoutS,
		"timeout_count":         timeoutCount,
		"effective_top_k":       requestTopK,
		"evaluation_mode":       mode,
		"ppr_forced_disabled":   mode == "stable",
	}

	return utils.RetrievalTuningEvaluationResult{
		Metrics:        metrics,
		AvgElapsedMS:   avgElapsed,
		FailureSummary: failureSummary,
	}, nil
}

func tuningNestedValue(data map[string]any, path string, defaultValue any) any {
	var cur any = data
	for _, part := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return defaultValue
		}
		val, exists := obj[part]
		if !exists {
			return defaultValue
		}
		cur = val
	}
	return cur
}

func tuningClampInt(value any, fallback, low, high int) int {
	parsed := fallback
	switch v := value.(type) {
	case int:
		parsed = v
	case int64:
		parsed = int(v)
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			parsed = int(v)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			parsed = n
		}
	}
	if parsed < low {
		return low
	}
	if parsed > high {
		return high
	}
	return parsed
}

func tuningBoolValue(value any, fallback bool) bool {
	switch v := value.(type) {
	case bool:
		return v
	case int:
		return v != 0
	case float64:
		return v != 0
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "on":
			return true
		case "false", "0", "no", "off":
			return false
		}
	}
	return fallback
}

func tuningStringValue(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

func tuningRound(value float64, digits int) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	scale := math.Pow(10, float64(digits))
	return math.Round(value*scale) / scale
}
