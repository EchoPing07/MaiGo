package services

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"go.uber.org/zap"
)

const (
	llmCacheFocusedTask       = "replyer"
	llmCacheFocusedPlanner    = "planner"
	llmCachePromptPoolSize    = 128
	llmCachePrefixBlockSize   = 256
	llmCacheMaxTotalPoolBytes = 32 * 1024 * 1024
	llmCacheSnippetLimit      = 160
	llmCacheSummaryLimit      = 5
	fnvOffset64               = uint64(14695981039346656037)
	fnvPrime64                = uint64(1099511628211)
)

var llmCacheExcludedRequestTypes = map[string]struct{}{
	"A_Memorix.ChatSummarization": {},
	"expression.learner":          {},
	"jargon.learner":              {},
	"reply.effect_judge":          {},
}

// LLMCacheStat 对齐 Python LLMCacheStat 的聚合字段
type LLMCacheStat struct {
	TaskName                         string         `json:"task_name"`
	RequestType                      string         `json:"request_type"`
	ModelName                        string         `json:"model_name"`
	SessionID                        string         `json:"session_id"`
	Calls                            int            `json:"calls"`
	CacheReportedCalls               int            `json:"cache_reported_calls"`
	PromptTokens                     int64          `json:"prompt_tokens"`
	PromptCacheHitTokens             int64          `json:"prompt_cache_hit_tokens"`
	PromptCacheMissTokens            int64          `json:"prompt_cache_miss_tokens"`
	TheoreticalPromptCacheHitTokens  int64          `json:"theoretical_prompt_cache_hit_tokens"`
	TheoreticalPromptCacheMissTokens int64          `json:"theoretical_prompt_cache_miss_tokens"`
	TheoreticalComparedCalls         int            `json:"theoretical_compared_calls"`
	TheoreticalCachePoolHits         int            `json:"theoretical_cache_pool_hits"`
	CommonPrefixRateTotal            float64        `json:"-"`
	SuspectedContextSlidingCalls     int            `json:"suspected_context_sliding_calls"`
	SlidingDroppedMessagesTotal      int            `json:"sliding_dropped_messages_total"`
	SlidingAlignedMessagesTotal      int            `json:"sliding_aligned_messages_total"`
	DynamicDiffCounts                map[string]int `json:"dynamic_diff_counts"`
}

func (s *LLMCacheStat) promptCacheTotalTokens() int64 {
	return s.PromptCacheHitTokens + s.PromptCacheMissTokens
}

func (s *LLMCacheStat) promptCacheHitRate() float64 {
	total := s.promptCacheTotalTokens()
	if total <= 0 {
		return 0
	}
	return float64(s.PromptCacheHitTokens) / float64(total) * 100
}

func (s *LLMCacheStat) theoreticalTotalTokens() int64 {
	return s.TheoreticalPromptCacheHitTokens + s.TheoreticalPromptCacheMissTokens
}

func (s *LLMCacheStat) theoreticalHitRate() float64 {
	total := s.theoreticalTotalTokens()
	if total <= 0 {
		return 0
	}
	return float64(s.TheoreticalPromptCacheHitTokens) / float64(total) * 100
}

func round2(value float64) float64 { return math.Round(value*100) / 100 }

func (s *LLMCacheStat) topDynamicDiffPaths() string {
	if len(s.DynamicDiffCounts) == 0 {
		return ""
	}
	type pair struct {
		Path  string
		Count int
	}
	items := make([]pair, 0, len(s.DynamicDiffCounts))
	for path, count := range s.DynamicDiffCounts {
		items = append(items, pair{Path: path, Count: count})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Count != items[j].Count {
			return items[i].Count > items[j].Count
		}
		return items[i].Path < items[j].Path
	})
	if len(items) > llmCacheSummaryLimit {
		items = items[:llmCacheSummaryLimit]
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		parts = append(parts, item.Path+" ("+strconv.Itoa(item.Count)+")")
	}
	return strings.Join(parts, "; ")
}

// ToMap 对齐 Python LLMCacheStat.to_dict
func (s *LLMCacheStat) ToMap() map[string]any {
	avgCommonPrefix := 0.0
	if s.Calls > 0 {
		avgCommonPrefix = s.CommonPrefixRateTotal / float64(s.Calls)
	}
	droppedAvg := 0.0
	alignedAvg := 0.0
	if s.SuspectedContextSlidingCalls > 0 {
		droppedAvg = float64(s.SlidingDroppedMessagesTotal) / float64(s.SuspectedContextSlidingCalls)
		alignedAvg = float64(s.SlidingAlignedMessagesTotal) / float64(s.SuspectedContextSlidingCalls)
	}
	return map[string]any{
		"task_name": s.TaskName, "request_type": s.RequestType, "model_name": s.ModelName, "session_id": s.SessionID,
		"calls": s.Calls, "cache_reported_calls": s.CacheReportedCalls, "prompt_tokens": s.PromptTokens,
		"prompt_cache_hit_tokens": s.PromptCacheHitTokens, "prompt_cache_miss_tokens": s.PromptCacheMissTokens,
		"prompt_cache_hit_rate":                round2(s.promptCacheHitRate()),
		"theoretical_prompt_cache_hit_tokens":  s.TheoreticalPromptCacheHitTokens,
		"theoretical_prompt_cache_miss_tokens": s.TheoreticalPromptCacheMissTokens,
		"theoretical_compared_calls":           s.TheoreticalComparedCalls,
		"theoretical_cache_pool_hits":          s.TheoreticalCachePoolHits,
		"theoretical_prompt_cache_hit_rate":    round2(s.theoreticalHitRate()),
		"prompt_cache_hit_rate_delta":          round2(s.promptCacheHitRate() - s.theoreticalHitRate()),
		"avg_common_prefix_rate":               round2(avgCommonPrefix),
		"suspected_context_sliding_calls":      s.SuspectedContextSlidingCalls,
		"avg_sliding_dropped_messages":         round2(droppedAvg),
		"avg_sliding_aligned_messages":         round2(alignedAvg),
		"top_dynamic_diff_paths":               s.topDynamicDiffPaths(),
	}
}

type llmCacheKey struct {
	TaskName, RequestType, ModelName, SessionID string
}

type cachedPromptEntry struct {
	raw          string
	prefixHashes []uint64
	msgHashes    []uint64
	msgCount     int
	firstRole    string
	lastRole     string
	validJSON    bool
	sizeBytes    int
	seq          uint64
}

type theoreticalMatch struct {
	HitTokens         int64
	MissTokens        int64
	HitRate           float64
	Compared          bool
	PoolSize          int
	BestMatchRank     int
	BestEntry         *cachedPromptEntry
	CommonPrefixChars int
}

type dynamicDiff struct {
	Path, Previous, Current string
}

type promptDiagnostics struct {
	CommonPrefixRate           float64
	CurrentMessageCount        int
	BestMatchMessageCount      int
	CommonPrefixMessages       int
	CommonSuffixMessages       int
	PromptGrowthChars          int
	LongestAlignedOverlap      int
	AlignedPreviousStartIndex  int
	AlignedCurrentStartIndex   int
	SuspectedContextSliding    bool
	SlidingDroppedHeadMessages int
	SlidingAlignedMessages     int
	SlidingNewTailMessages     int
	CurrentFirstRole           string
	BestFirstRole              string
	CurrentLastRole            string
	BestLastRole               string
}

type llmCacheStore struct {
	mu               sync.Mutex
	stats            map[llmCacheKey]*LLMCacheStat
	promptPools      map[llmCacheKey][]*cachedPromptEntry
	poolBytes        int
	nextPromptSeq    uint64
	enabled          func() bool
	eventSink        func(map[string]any)
	totalCalls       int
	callsInRun       int
	callsSinceReport int
	lastReportAt     time.Time
	reportDir        string
}

var (
	llmCacheProcessStartedAt = time.Now()
	llmCacheRunID            = newLLMCacheRunID()
	globalLLMCacheStore      = &llmCacheStore{
		stats:       map[llmCacheKey]*LLMCacheStat{},
		promptPools: map[llmCacheKey][]*cachedPromptEntry{},
		enabled:     func() bool { return false },
	}
)

// newLLMCacheRunID 对齐 Python RUN_ID：yyyyMMddHHmmss-8hex
func newLLMCacheRunID() string {
	stamp := time.Now().Format("20060102150405")
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return stamp + "-00000000"
	}
	return stamp + "-" + hex.EncodeToString(suffix)
}

// ConfigureLLMCacheStats 注入启用判定与事件落盘回调
func ConfigureLLMCacheStats(enabled func() bool, eventSink func(map[string]any)) {
	globalLLMCacheStore.mu.Lock()
	defer globalLLMCacheStore.mu.Unlock()
	if enabled == nil {
		enabled = func() bool { return false }
	}
	globalLLMCacheStore.enabled = enabled
	globalLLMCacheStore.eventSink = eventSink
}

func normalizeCacheText(value, fallback string) string {
	text := strings.TrimSpace(value)
	if text == "" {
		return fallback
	}
	return text
}

func normalizeLLMCacheTokens(promptTokens, hitTokens, missTokens int64) (int64, int64, bool) {
	if hitTokens < 0 {
		hitTokens = 0
	}
	if missTokens < 0 {
		missTokens = 0
	}
	reported := hitTokens > 0 || missTokens > 0
	if missTokens == 0 && hitTokens > 0 {
		missTokens = promptTokens - hitTokens
		if missTokens < 0 {
			missTokens = 0
		}
	} else if hitTokens == 0 && missTokens == 0 && promptTokens > 0 {
		missTokens = promptTokens
	}
	return hitTokens, missTokens, reported
}

func fnvWriteByte(h uint64, b byte) uint64 {
	h ^= uint64(b)
	return h * fnvPrime64
}

func fnvWriteString(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func fnvWriteUint64(h, v uint64) uint64 {
	for i := 0; i < 8; i++ {
		h ^= v & 0xff
		h *= fnvPrime64
		v >>= 8
	}
	return h
}

func computePrefixHashes(raw string) []uint64 {
	blocks := len(raw) / llmCachePrefixBlockSize
	if blocks == 0 {
		return nil
	}
	hashes := make([]uint64, blocks)
	h := fnvOffset64
	for b := 0; b < blocks; b++ {
		start := b * llmCachePrefixBlockSize
		h = fnvWriteString(h, raw[start:start+llmCachePrefixBlockSize])
		hashes[b] = h
	}
	return hashes
}

func hashJSONValue(h uint64, value any) uint64 {
	switch v := value.(type) {
	case nil:
		return fnvWriteByte(h, 'n')
	case bool:
		h = fnvWriteByte(h, 'b')
		if v {
			return fnvWriteByte(h, 1)
		}
		return fnvWriteByte(h, 0)
	case float64:
		h = fnvWriteByte(h, 'f')
		return fnvWriteUint64(h, math.Float64bits(v))
	case string:
		h = fnvWriteByte(h, 's')
		h = fnvWriteUint64(h, uint64(len(v)))
		return fnvWriteString(h, v)
	case []any:
		h = fnvWriteByte(h, '[')
		h = fnvWriteUint64(h, uint64(len(v)))
		for _, elem := range v {
			h = hashJSONValue(h, elem)
		}
		return h
	case map[string]any:
		h = fnvWriteByte(h, '{')
		h = fnvWriteUint64(h, uint64(len(v)))
		var stackKeys [8]string
		var keys []string
		if len(v) <= len(stackKeys) {
			keys = stackKeys[:0]
		} else {
			keys = make([]string, 0, len(v))
		}
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			h = fnvWriteUint64(h, uint64(len(k)))
			h = fnvWriteString(h, k)
			h = hashJSONValue(h, v[k])
		}
		return h
	default:
		h = fnvWriteByte(h, '?')
		return fnvWriteString(h, fmt.Sprint(v))
	}
}

func jsonValueEqual(left, right any) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	switch l := left.(type) {
	case bool:
		r, ok := right.(bool)
		return ok && l == r
	case float64:
		r, ok := right.(float64)
		return ok && math.Float64bits(l) == math.Float64bits(r)
	case string:
		r, ok := right.(string)
		return ok && l == r
	case []any:
		r, ok := right.([]any)
		if !ok || len(l) != len(r) {
			return false
		}
		for i := range l {
			if !jsonValueEqual(l[i], r[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		r, ok := right.(map[string]any)
		if !ok || len(l) != len(r) {
			return false
		}
		for k, lv := range l {
			rv, exists := r[k]
			if !exists || !jsonValueEqual(lv, rv) {
				return false
			}
		}
		return true
	default:
		return fmt.Sprintf("%T", left) == fmt.Sprintf("%T", right) && fmt.Sprint(left) == fmt.Sprint(right)
	}
}

func extractPromptMessages(payload any) []map[string]any {
	obj, ok := payload.(map[string]any)
	if !ok || obj == nil {
		return nil
	}
	list, _ := obj["messages"].([]any)
	if len(list) == 0 {
		return nil
	}
	messages := make([]map[string]any, 0, len(list))
	for _, item := range list {
		message, ok := item.(map[string]any)
		if !ok {
			continue
		}
		messages = append(messages, message)
	}
	return messages
}

func buildCachedPromptEntry(raw string) (*cachedPromptEntry, any, []map[string]any) {
	entry := &cachedPromptEntry{raw: raw}
	if raw == "" {
		return entry, nil, nil
	}
	entry.prefixHashes = computePrefixHashes(raw)
	var payload any
	if err := sonic.ConfigStd.UnmarshalFromString(raw, &payload); err == nil {
		entry.validJSON = true
		messages := extractPromptMessages(payload)
		if len(messages) > 0 {
			hashes := make([]uint64, len(messages))
			for i, msg := range messages {
				hashes[i] = hashJSONValue(fnvOffset64, msg)
			}
			entry.msgHashes = hashes
			entry.msgCount = len(messages)
			entry.firstRole = messageRole(messages, 0)
			entry.lastRole = messageRole(messages, len(messages)-1)
		}
		entry.sizeBytes = len(raw) + len(entry.prefixHashes)*8 + len(entry.msgHashes)*8
		return entry, payload, messages
	}
	entry.sizeBytes = len(raw) + len(entry.prefixHashes)*8
	return entry, nil, nil
}

func longestCommonPrefix(left, right string) int {
	return longestCommonPrefixFrom(left, right, 0)
}

func longestCommonPrefixFrom(left, right string, start int) int {
	limit := len(left)
	if len(right) < limit {
		limit = len(right)
	}
	i := start
	const chunk = 256
	for i+chunk <= limit && left[i:i+chunk] == right[i:i+chunk] {
		i += chunk
	}
	for i < limit && left[i] == right[i] {
		i++
	}
	return i
}

func calculateTheoreticalMatch(promptTokens int64, current *cachedPromptEntry, pool []*cachedPromptEntry) theoreticalMatch {
	if current == nil || current.raw == "" {
		return theoreticalMatch{}
	}
	if len(pool) == 0 {
		return theoreticalMatch{MissTokens: promptTokens, Compared: true}
	}
	promptText := current.raw
	bestPrefix := 0
	bestRank := 0
	var bestEntry *cachedPromptEntry
	for index := len(pool) - 1; index >= 0; index-- {
		if bestPrefix >= len(promptText) {
			break
		}
		cand := pool[index]
		if len(cand.raw) <= bestPrefix {
			continue
		}
		if bestPrefix >= llmCachePrefixBlockSize {
			blockIdx := bestPrefix/llmCachePrefixBlockSize - 1
			if cand.prefixHashes[blockIdx] != current.prefixHashes[blockIdx] {
				continue
			}
		}
		if bestPrefix > 0 {
			if cand.raw[bestPrefix] != promptText[bestPrefix] {
				continue
			}
			if cand.raw[:bestPrefix] != promptText[:bestPrefix] {
				continue
			}
			prefix := longestCommonPrefixFrom(cand.raw, promptText, bestPrefix+1)
			bestPrefix = prefix
			bestRank = len(pool) - index
			bestEntry = cand
			continue
		}
		if cand.raw[0] != promptText[0] {
			continue
		}
		prefix := longestCommonPrefixFrom(cand.raw, promptText, 1)
		if prefix > bestPrefix {
			bestPrefix = prefix
			bestRank = len(pool) - index
			bestEntry = cand
		}
	}
	rate := float64(bestPrefix) / float64(len(promptText))
	hit := int64(math.Round(float64(promptTokens) * rate))
	if hit > promptTokens {
		hit = promptTokens
	}
	miss := promptTokens - hit
	if miss < 0 {
		miss = 0
	}
	return theoreticalMatch{
		HitTokens: hit, MissTokens: miss, HitRate: rate * 100, Compared: true,
		PoolSize: len(pool), BestMatchRank: bestRank, BestEntry: bestEntry, CommonPrefixChars: bestPrefix,
	}
}

func summarizeCacheValue(value any) string {
	var text string
	switch typed := value.(type) {
	case string:
		text = strings.ReplaceAll(typed, "\n", "\\n")
	case nil:
		text = "null"
	default:
		raw, err := sonic.ConfigStd.Marshal(typed)
		if err != nil {
			text = fmt.Sprint(typed)
		} else {
			text = string(raw)
		}
	}
	if len(text) > llmCacheSnippetLimit {
		return text[:llmCacheSnippetLimit] + "..."
	}
	return text
}

func findFirstStructuralDiff(previous, current any, path string) *dynamicDiff {
	switch p := previous.(type) {
	case map[string]any:
		c, ok := current.(map[string]any)
		if !ok {
			return &dynamicDiff{Path: path + ".__type__", Previous: "dict", Current: fmt.Sprintf("%T", current)}
		}
		keys := map[string]struct{}{}
		for key := range p {
			keys[key] = struct{}{}
		}
		for key := range c {
			keys[key] = struct{}{}
		}
		ordered := make([]string, 0, len(keys))
		for key := range keys {
			ordered = append(ordered, key)
		}
		sort.Strings(ordered)
		for _, key := range ordered {
			keyPath := path + "." + key
			pv, pok := p[key]
			cv, cok := c[key]
			if !pok {
				return &dynamicDiff{Path: keyPath, Previous: "<missing>", Current: summarizeCacheValue(cv)}
			}
			if !cok {
				return &dynamicDiff{Path: keyPath, Previous: summarizeCacheValue(pv), Current: "<missing>"}
			}
			if diff := findFirstStructuralDiff(pv, cv, keyPath); diff != nil {
				return diff
			}
		}
		return nil
	case []any:
		c, ok := current.([]any)
		if !ok {
			return &dynamicDiff{Path: path + ".__type__", Previous: "list", Current: fmt.Sprintf("%T", current)}
		}
		limit := len(p)
		if len(c) > limit {
			limit = len(c)
		}
		for index := 0; index < limit; index++ {
			indexPath := fmt.Sprintf("%s[%d]", path, index)
			if index >= len(p) {
				return &dynamicDiff{Path: indexPath, Previous: "<missing>", Current: summarizeCacheValue(c[index])}
			}
			if index >= len(c) {
				return &dynamicDiff{Path: indexPath, Previous: summarizeCacheValue(p[index]), Current: "<missing>"}
			}
			if diff := findFirstStructuralDiff(p[index], c[index], indexPath); diff != nil {
				return diff
			}
		}
		return nil
	}
	if fmt.Sprintf("%T", previous) != fmt.Sprintf("%T", current) {
		return &dynamicDiff{Path: path + ".__type__", Previous: fmt.Sprintf("%T", previous), Current: fmt.Sprintf("%T", current)}
	}
	if fmt.Sprint(previous) == fmt.Sprint(current) {
		return nil
	}
	if p, ok := previous.(string); ok {
		c, ok := current.(string)
		if ok {
			index := longestCommonPrefix(p, c)
			return &dynamicDiff{Path: fmt.Sprintf("%s@char%d", path, index), Previous: summarizeCacheValue(p[index:]), Current: summarizeCacheValue(c[index:])}
		}
	}
	return &dynamicDiff{Path: path, Previous: summarizeCacheValue(previous), Current: summarizeCacheValue(current)}
}

func diagnoseDynamicDiff(previous *cachedPromptEntry, previousPayload any, current *cachedPromptEntry, currentPayload any) dynamicDiff {
	if current == nil || current.raw == "" {
		return dynamicDiff{Path: "prompt_text.unavailable"}
	}
	if previous == nil || previous.raw == "" {
		return dynamicDiff{Path: "cache_pool.empty", Current: summarizeCacheValue(current.raw)}
	}
	if !previous.validJSON || !current.validJSON {
		index := longestCommonPrefix(previous.raw, current.raw)
		return dynamicDiff{Path: fmt.Sprintf("raw_prompt@char%d", index), Previous: summarizeCacheValue(previous.raw[index:]), Current: summarizeCacheValue(current.raw[index:])}
	}
	if previous.raw == current.raw {
		return dynamicDiff{Path: "identical"}
	}
	if diff := findFirstStructuralDiff(previousPayload, currentPayload, "root"); diff != nil {
		return *diff
	}
	return dynamicDiff{Path: "identical"}
}

func messageRole(messages []map[string]any, index int) string {
	if len(messages) == 0 {
		return ""
	}
	if index < 0 {
		index += len(messages)
	}
	if index < 0 || index >= len(messages) {
		return ""
	}
	role, _ := messages[index]["role"].(string)
	return role
}

type alignment struct{ PreviousStart, CurrentStart, Length int }

func longestMessageAlignment(prevHashes, currHashes []uint64, prevMsgs, currMsgs []map[string]any) alignment {
	n := len(prevHashes)
	m := len(currHashes)
	if n == 0 || m == 0 {
		return alignment{}
	}
	nextRow := make([]int, m+1)
	currRow := make([]int, m+1)
	best := alignment{}
	for i := n - 1; i >= 0; i-- {
		currRow[m] = 0
		for j := m - 1; j >= 0; j-- {
			if prevHashes[i] == currHashes[j] && jsonValueEqual(prevMsgs[i], currMsgs[j]) {
				length := 1 + nextRow[j+1]
				currRow[j] = length
				if length >= best.Length {
					best = alignment{PreviousStart: i, CurrentStart: j, Length: length}
				}
			} else {
				currRow[j] = 0
			}
		}
		nextRow, currRow = currRow, nextRow
	}
	return best
}

func diagnosePrompt(best *cachedPromptEntry, bestMessages []map[string]any, current *cachedPromptEntry, currentMessages []map[string]any, prefixChars int) promptDiagnostics {
	bestCount := 0
	var bestHashes []uint64
	bestLen := 0
	bestFirstRole := ""
	bestLastRole := ""
	if best != nil {
		bestLen = len(best.raw)
		if len(best.msgHashes) == len(bestMessages) {
			bestCount = best.msgCount
			bestHashes = best.msgHashes
			bestFirstRole = best.firstRole
			bestLastRole = best.lastRole
		}
	}
	currCount := 0
	var currHashes []uint64
	if len(current.msgHashes) == len(currentMessages) {
		currCount = current.msgCount
		currHashes = current.msgHashes
	}
	diag := promptDiagnostics{CurrentMessageCount: currCount, BestMatchMessageCount: bestCount}
	if current.raw == "" {
		return diag
	}
	diag.CommonPrefixRate = float64(prefixChars) / float64(len(current.raw)) * 100
	diag.PromptGrowthChars = len(current.raw) - bestLen
	commonPrefix := 0
	for commonPrefix < len(bestHashes) && commonPrefix < len(currHashes) &&
		bestHashes[commonPrefix] == currHashes[commonPrefix] &&
		jsonValueEqual(bestMessages[commonPrefix], currentMessages[commonPrefix]) {
		commonPrefix++
	}
	commonSuffix := 0
	for commonSuffix < len(bestHashes)-commonPrefix && commonSuffix < len(currHashes)-commonPrefix &&
		bestHashes[len(bestHashes)-1-commonSuffix] == currHashes[len(currHashes)-1-commonSuffix] &&
		jsonValueEqual(bestMessages[len(bestMessages)-1-commonSuffix], currentMessages[len(currentMessages)-1-commonSuffix]) {
		commonSuffix++
	}
	diag.CommonPrefixMessages = commonPrefix
	diag.CommonSuffixMessages = commonSuffix
	align := longestMessageAlignment(bestHashes, currHashes, bestMessages, currentMessages)
	diag.LongestAlignedOverlap = align.Length
	diag.AlignedPreviousStartIndex = align.PreviousStart
	diag.AlignedCurrentStartIndex = align.CurrentStart
	if align.PreviousStart > align.CurrentStart && align.Length > commonPrefix {
		diag.SuspectedContextSliding = true
		diag.SlidingDroppedHeadMessages = align.PreviousStart - align.CurrentStart
		diag.SlidingAlignedMessages = align.Length
		diag.SlidingNewTailMessages = len(currHashes) - align.CurrentStart - align.Length
		if diag.SlidingNewTailMessages < 0 {
			diag.SlidingNewTailMessages = 0
		}
	}
	diag.CurrentFirstRole = current.firstRole
	diag.BestFirstRole = bestFirstRole
	diag.CurrentLastRole = current.lastRole
	diag.BestLastRole = bestLastRole
	return diag
}

func (s *llmCacheStore) appendPromptLocked(key llmCacheKey, entry *cachedPromptEntry) {
	s.nextPromptSeq++
	entry.seq = s.nextPromptSeq
	pool := append(s.promptPools[key], entry)
	s.poolBytes += entry.sizeBytes
	if len(pool) > llmCachePromptPoolSize {
		excess := len(pool) - llmCachePromptPoolSize
		for i := 0; i < excess; i++ {
			s.poolBytes -= pool[i].sizeBytes
		}
		copy(pool, pool[excess:])
		for i := len(pool) - excess; i < len(pool); i++ {
			pool[i] = nil
		}
		pool = pool[:llmCachePromptPoolSize]
	}
	s.promptPools[key] = pool
	for s.poolBytes > llmCacheMaxTotalPoolBytes {
		var victimKey llmCacheKey
		var oldestSeq uint64
		found := false
		for k, entries := range s.promptPools {
			if len(entries) == 0 {
				continue
			}
			if k == key && len(entries) <= 1 {
				continue
			}
			if !found || entries[0].seq < oldestSeq {
				found = true
				victimKey = k
				oldestSeq = entries[0].seq
			}
		}
		if !found {
			break
		}
		entries := s.promptPools[victimKey]
		s.poolBytes -= entries[0].sizeBytes
		copy(entries, entries[1:])
		entries[len(entries)-1] = nil
		entries = entries[:len(entries)-1]
		if len(entries) == 0 {
			delete(s.promptPools, victimKey)
		} else {
			s.promptPools[victimKey] = entries
		}
	}
}

// RecordLLMCacheUsage 记录一次 replyer/planner prompt cache 使用事件
func RecordLLMCacheUsage(taskName, requestType, modelName, sessionID string, promptTokens, hitTokens, missTokens int64, promptText string) {
	store := globalLLMCacheStore
	store.mu.Lock()
	enabled := store.enabled
	store.mu.Unlock()
	if enabled == nil || !enabled() {
		return
	}
	normalizedTask := strings.TrimSpace(taskName)
	if normalizedTask != llmCacheFocusedTask && normalizedTask != llmCacheFocusedPlanner {
		return
	}
	normalizedRequest := normalizeCacheText(requestType, "unknown")
	if _, excluded := llmCacheExcludedRequestTypes[normalizedRequest]; excluded {
		return
	}
	key := llmCacheKey{TaskName: normalizedTask, RequestType: normalizedRequest, ModelName: normalizeCacheText(modelName, "unknown"), SessionID: normalizeCacheText(sessionID, "unknown")}
	if promptTokens < 0 {
		promptTokens = 0
	}
	hitTokens, missTokens, reported := normalizeLLMCacheTokens(promptTokens, hitTokens, missTokens)

	currentEntry, currentPayload, currentMessages := buildCachedPromptEntry(promptText)

	store.mu.Lock()
	pool := append([]*cachedPromptEntry(nil), store.promptPools[key]...)
	store.mu.Unlock()

	match := calculateTheoreticalMatch(promptTokens, currentEntry, pool)
	var bestPayload any
	var bestMessages []map[string]any
	if match.BestEntry != nil && match.BestEntry.validJSON {
		if match.BestEntry.raw == currentEntry.raw && currentEntry.validJSON {
			bestPayload = currentPayload
			bestMessages = currentMessages
		} else if err := sonic.ConfigStd.UnmarshalFromString(match.BestEntry.raw, &bestPayload); err == nil {
			bestMessages = extractPromptMessages(bestPayload)
		}
	}
	diff := diagnoseDynamicDiff(match.BestEntry, bestPayload, currentEntry, currentPayload)
	diag := diagnosePrompt(match.BestEntry, bestMessages, currentEntry, currentMessages, match.CommonPrefixChars)

	store.mu.Lock()
	if promptText != "" {
		store.appendPromptLocked(key, currentEntry)
	}
	stat := store.stats[key]
	if stat == nil {
		stat = &LLMCacheStat{TaskName: key.TaskName, RequestType: key.RequestType, ModelName: key.ModelName, SessionID: key.SessionID, DynamicDiffCounts: map[string]int{}}
		store.stats[key] = stat
	}
	stat.Calls++
	stat.PromptTokens += promptTokens
	stat.PromptCacheHitTokens += hitTokens
	stat.PromptCacheMissTokens += missTokens
	stat.TheoreticalPromptCacheHitTokens += match.HitTokens
	stat.TheoreticalPromptCacheMissTokens += match.MissTokens
	stat.CommonPrefixRateTotal += diag.CommonPrefixRate
	if diag.SuspectedContextSliding {
		stat.SuspectedContextSlidingCalls++
		stat.SlidingDroppedMessagesTotal += diag.SlidingDroppedHeadMessages
		stat.SlidingAlignedMessagesTotal += diag.SlidingAlignedMessages
	}
	stat.DynamicDiffCounts[diff.Path]++
	if reported {
		stat.CacheReportedCalls++
	}
	if match.Compared {
		stat.TheoreticalComparedCalls++
	}
	if match.HitTokens > 0 {
		stat.TheoreticalCachePoolHits++
	}
	store.totalCalls++
	store.callsInRun++
	store.callsSinceReport++
	callIndex := store.callsInRun
	sink := store.eventSink
	store.mu.Unlock()

	apiRate := cacheRate(hitTokens, missTokens)
	event := map[string]any{
		"created_at": time.Now().Format(llmCacheReportTimeLayout), "run_id": llmCacheRunID,
		"process_started_at": llmCacheProcessStartedAt.Format(llmCacheReportTimeLayout), "call_index_in_run": callIndex,
		"task_name": key.TaskName, "request_type": key.RequestType,
		"model_name": key.ModelName, "session_id": key.SessionID, "prompt_tokens": promptTokens,
		"prompt_chars": len(promptText), "prompt_cache_hit_tokens": hitTokens, "prompt_cache_miss_tokens": missTokens,
		"prompt_cache_hit_rate":               round2(apiRate),
		"theoretical_prompt_cache_hit_tokens": match.HitTokens, "theoretical_prompt_cache_miss_tokens": match.MissTokens,
		"theoretical_prompt_cache_hit_rate": round2(match.HitRate), "theoretical_cache_pool_size": match.PoolSize,
		"theoretical_best_match_rank": match.BestMatchRank, "theoretical_common_prefix_chars": match.CommonPrefixChars,
		"theoretical_common_prefix_rate": round2(diag.CommonPrefixRate),
		"current_message_count":          diag.CurrentMessageCount, "best_match_message_count": diag.BestMatchMessageCount,
		"common_prefix_messages": diag.CommonPrefixMessages, "common_suffix_messages": diag.CommonSuffixMessages,
		"prompt_growth_chars": diag.PromptGrowthChars, "longest_aligned_message_overlap": diag.LongestAlignedOverlap,
		"aligned_previous_start_index": diag.AlignedPreviousStartIndex, "aligned_current_start_index": diag.AlignedCurrentStartIndex,
		"suspected_context_sliding":     diag.SuspectedContextSliding,
		"sliding_dropped_head_messages": diag.SlidingDroppedHeadMessages, "sliding_aligned_messages": diag.SlidingAlignedMessages,
		"sliding_new_tail_messages":  diag.SlidingNewTailMessages,
		"current_first_message_role": diag.CurrentFirstRole, "best_first_message_role": diag.BestFirstRole,
		"current_last_message_role": diag.CurrentLastRole, "best_last_message_role": diag.BestLastRole,
		"prompt_cache_hit_rate_delta": round2(apiRate - match.HitRate), "dynamic_diff_path": diff.Path,
		"dynamic_diff_previous": diff.Previous, "dynamic_diff_current": diff.Current,
		"cache_reported": reported, "theoretical_compared": match.Compared,
	}
	if sink != nil {
		sink(event)
	}
	appendLLMCacheUsageEvent(event)
	maybeWriteLLMCacheReports(GetLLMCacheStatsSnapshot())
}

// GetLLMCacheStatsSnapshot 返回当前进程内快照
func GetLLMCacheStatsSnapshot() []map[string]any {
	store := globalLLMCacheStore
	store.mu.Lock()
	defer store.mu.Unlock()
	out := make([]map[string]any, 0, len(store.stats))
	for _, stat := range store.stats {
		out = append(out, stat.ToMap())
	}
	return out
}

// ResetLLMCacheStats 清空进程内统计
func ResetLLMCacheStats() {
	store := globalLLMCacheStore
	store.mu.Lock()
	defer store.mu.Unlock()
	store.stats = map[llmCacheKey]*LLMCacheStat{}
	store.promptPools = map[llmCacheKey][]*cachedPromptEntry{}
	store.poolBytes = 0
	store.nextPromptSeq = 0
	store.totalCalls = 0
	store.callsInRun = 0
	store.callsSinceReport = 0
	store.lastReportAt = time.Time{}
}

// LogLLMCacheStatsSummary 返回高低命中率摘要，供调用方记录日志
func LogLLMCacheStatsSummary(snapshot []map[string]any) (low, high []map[string]any) {
	if snapshot == nil {
		snapshot = GetLLMCacheStatsSnapshot()
	}
	if len(snapshot) == 0 {
		return nil, nil
	}
	sorted := append([]map[string]any(nil), snapshot...)
	sort.Slice(sorted, func(i, j int) bool {
		left, _ := sorted[i]["prompt_cache_hit_rate"].(float64)
		right, _ := sorted[j]["prompt_cache_hit_rate"].(float64)
		if left != right {
			return left < right
		}
		return toInt64(sorted[i]["prompt_cache_miss_tokens"]) > toInt64(sorted[j]["prompt_cache_miss_tokens"])
	})
	limit := llmCacheSummaryLimit
	if len(sorted) < limit {
		limit = len(sorted)
	}
	low = append(low, sorted[:limit]...)
	for index := len(sorted) - 1; index >= len(sorted)-limit; index-- {
		high = append(high, sorted[index])
	}
	return low, high
}

func toInt64(value any) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int:
		return int64(typed)
	case float64:
		return int64(typed)
	}
	return 0
}

// formatLLMCacheStatsLine 对齐 Python _format_stat 的日志行
func formatLLMCacheStatsLine(item map[string]any) string {
	return fmt.Sprintf(
		"%s/%s/%s: api_hit_rate=%.2f%%, theory_hit_rate=%.2f%%, delta=%.2f%%, avg_prefix=%.2f%%, sliding_calls=%d, top_dynamic=%s, hit=%d, miss=%d, prompt=%d, calls=%d, reported=%d",
		cacheString(item, "task_name"), cacheString(item, "request_type"), cacheString(item, "model_name"),
		cacheFloat(item, "prompt_cache_hit_rate"), cacheFloat(item, "theoretical_prompt_cache_hit_rate"),
		cacheFloat(item, "prompt_cache_hit_rate_delta"), cacheFloat(item, "avg_common_prefix_rate"),
		cacheInt(item, "suspected_context_sliding_calls"), cacheString(item, "top_dynamic_diff_paths"),
		cacheInt(item, "prompt_cache_hit_tokens"), cacheInt(item, "prompt_cache_miss_tokens"),
		cacheInt(item, "prompt_tokens"), cacheInt(item, "calls"), cacheInt(item, "cache_reported_calls"),
	)
}

// logLLMCacheStatsSummary 对齐 Python log_llm_cache_stats_summary 的日志内容
func logLLMCacheStatsSummary(snapshot []map[string]any) {
	if snapshot == nil {
		snapshot = GetLLMCacheStatsSnapshot()
	}
	if len(snapshot) == 0 {
		return
	}
	low, high := LogLLMCacheStatsSummary(snapshot)
	lowLines := make([]string, 0, len(low))
	for _, item := range low {
		lowLines = append(lowLines, formatLLMCacheStatsLine(item))
	}
	highLines := make([]string, 0, len(high))
	for _, item := range high {
		highLines = append(highLines, formatLLMCacheStatsLine(item))
	}
	zap.L().Info("LLM prompt cache 统计摘要\n低命中调用点:\n- " + strings.Join(lowLines, "\n- ") +
		"\n高命中调用点:\n- " + strings.Join(highLines, "\n- "))
}
