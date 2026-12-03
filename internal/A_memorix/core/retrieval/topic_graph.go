package retrieval

import (
	"context"
	"math"
	"regexp"
	"strings"
)

var (
	topicPureNoisePattern = regexp.MustCompile(`^[\s\W_]+$`)
	topicRepeatedLaugh    = regexp.MustCompile(`^[哈嘿嘻呵啊哦嗯唔啦呀噢唉卧槽草6\s\W_]+$`)
)

// TopicGraphConfig 控制近期群聊消息的图检索窗口和拒识阈值。
type TopicGraphConfig struct {
	MaxRecentMessages       int
	RecencyTieBreakStrength float64
	RecencyDecay            float64
	CandidateParagraphTopK  int
	CandidateGraphTopK      int
	QueryTriggerThreshold   float64
	MinimumRelevanceScore   float64
}

func DefaultTopicGraphConfig() TopicGraphConfig {
	return TopicGraphConfig{
		MaxRecentMessages:       6,
		RecencyTieBreakStrength: 0.20,
		RecencyDecay:            0.72,
		CandidateParagraphTopK:  32,
		CandidateGraphTopK:      96,
		QueryTriggerThreshold:   0.25,
		MinimumRelevanceScore:   0.12,
	}
}

// TopicGraphRetriever combines independently searched recent messages using salience,
// graph-enriched dual-path results, corroboration and a weak recency tie-break.
type TopicGraphRetriever struct {
	DualPath *DualPathRetriever
	Config   TopicGraphConfig
}

func NewTopicGraphRetriever(dualPath *DualPathRetriever, config *TopicGraphConfig) *TopicGraphRetriever {
	resolved := DefaultTopicGraphConfig()
	if config != nil {
		resolved = *config
	}
	if resolved.MaxRecentMessages < 1 {
		resolved.MaxRecentMessages = 6
	}
	if resolved.RecencyDecay <= 0 || resolved.RecencyDecay > 1 {
		resolved.RecencyDecay = 0.72
	}
	if resolved.CandidateParagraphTopK < 1 {
		resolved.CandidateParagraphTopK = 32
	}
	if resolved.CandidateGraphTopK < 1 {
		resolved.CandidateGraphTopK = 96
	}
	if resolved.QueryTriggerThreshold <= 0 {
		resolved.QueryTriggerThreshold = 0.25
	}
	if resolved.MinimumRelevanceScore <= 0 {
		resolved.MinimumRelevanceScore = 0.12
	}
	return &TopicGraphRetriever{DualPath: dualPath, Config: resolved}
}

type topicMessageResults struct {
	best   float64
	weight float64
	items  []RetrievalResult
}

// RetrieveFromMessages retrieves each recent message independently, then fuses paragraph
// evidence. The dual-path retriever supplies semantic, sparse and graph evidence.
func (r *TopicGraphRetriever) RetrieveFromMessages(ctx context.Context, messages []string, topK int, scope *RetrievalScope) ([]RetrievalResult, error) {
	if r == nil || r.DualPath == nil || topK <= 0 || (scope != nil && scope.Empty()) {
		return []RetrievalResult{}, nil
	}
	cleaned := cleanTopicGraphMessages(messages, r.Config.MaxRecentMessages)
	if len(cleaned) == 0 {
		return []RetrievalResult{}, nil
	}
	candidateTopK := max(topK*2, r.Config.CandidateParagraphTopK)
	candidateTopK = min(candidateTopK, r.Config.CandidateGraphTopK)
	messageResults := make([]topicMessageResults, len(cleaned))
	maxSalience := 0.0
	for index, message := range cleaned {
		limit := candidateTopK
		results, err := r.DualPath.Retrieve(ctx, message, &RetrieveOptions{TopK: &limit, Scope: scope})
		if err != nil {
			return nil, err
		}
		paragraphs := make([]RetrievalResult, 0, len(results))
		best := 0.0
		for _, item := range results {
			if item.ResultType != "paragraph" || strings.TrimSpace(item.HashValue) == "" {
				continue
			}
			if scope != nil {
				if _, allowed := scope.ParagraphIDs[item.HashValue]; !allowed {
					continue
				}
			}
			paragraphs = append(paragraphs, item)
			if item.Score > best {
				best = item.Score
			}
		}
		messageResults[index] = topicMessageResults{best: best, items: paragraphs}
		if best > maxSalience {
			maxSalience = best
		}
	}
	if maxSalience <= 0 {
		return []RetrievalResult{}, nil
	}

	maxWeight := 0.0
	recencyPrior := func(index int) float64 {
		return (1 - r.Config.RecencyTieBreakStrength) + r.Config.RecencyTieBreakStrength*math.Pow(r.Config.RecencyDecay, float64(len(messageResults)-1-index))
	}
	if maxSalience > 0.08 {
		for index := range messageResults {
			relativeSalience := messageResults[index].best / maxSalience
			weight := relativeSalience * recencyPrior(index)
			if relativeSalience < 0.22 {
				weight *= 0.05
			}
			messageResults[index].weight = weight
			if weight > maxWeight {
				maxWeight = weight
			}
		}
		latest := len(messageResults) - 1
		if latest >= 1 && messageResults[latest].best < 0.25*maxSalience &&
			messageResults[latest-1].best/maxSalience >= 0.45 && len([]rune(cleaned[latest])) <= 12 {
			candidate := 0.36 * maxWeight
			if candidate > messageResults[latest].weight {
				messageResults[latest].weight = candidate
			}
		}
	} else {
		for index := range messageResults {
			messageResults[index].weight = 0.30 * recencyPrior(index)
			if messageResults[index].weight > maxWeight {
				maxWeight = messageResults[index].weight
			}
		}
	}
	if maxWeight > 1e-8 {
		for index := range messageResults {
			messageResults[index].weight /= maxWeight
		}
	}

	type fused struct {
		item      RetrievalResult
		score     float64
		maxPart   float64
		partCount int
	}
	byHash := make(map[string]*fused)
	order := make([]string, 0)
	for _, message := range messageResults {
		if message.weight <= 0.02 || message.best <= 0 {
			continue
		}
		for _, item := range message.items {
			contribution := item.Score * message.weight
			current, exists := byHash[item.HashValue]
			if !exists {
				copy := item.Clone()
				current = &fused{item: copy, maxPart: contribution, partCount: 1}
				byHash[item.HashValue] = current
				order = append(order, item.HashValue)
				continue
			}
			if contribution > current.maxPart {
				current.score += current.maxPart * 0.15
				current.maxPart = contribution
			} else {
				current.score += contribution * 0.15
			}
			current.partCount++
			if item.Score > current.item.Score {
				current.item = item.Clone()
			}
		}
	}

	items := make([]RetrievalResult, 0, len(byHash))
	for _, hash := range order {
		entry := byHash[hash]
		entry.score += entry.maxPart
		if entry.score < r.Config.MinimumRelevanceScore {
			continue
		}
		entry.item.Score = entry.score
		if entry.item.Metadata == nil {
			entry.item.Metadata = map[string]any{}
		}
		entry.item.Metadata["topic_graph"] = map[string]any{
			"message_support_count": entry.partCount,
			"message_weight":        entry.maxPart,
		}
		items = append(items, entry.item)
	}
	if len(items) == 0 {
		return []RetrievalResult{}, nil
	}
	maximum := 0.0
	for _, item := range items {
		if item.Score > maximum {
			maximum = item.Score
		}
	}
	if maximum < r.Config.QueryTriggerThreshold {
		return []RetrievalResult{}, nil
	}
	sortResultsByScoreStable(items)
	if len(items) > topK {
		items = items[:topK]
	}
	return items, nil
}

func cleanTopicGraphMessages(messages []string, limit int) []string {
	if limit < 1 {
		limit = 6
	}
	cleaned := make([]string, 0, min(len(messages), limit))
	for _, raw := range messages {
		text := strings.TrimSpace(raw)
		if text == "" || topicPureNoisePattern.MatchString(text) || topicRepeatedLaugh.MatchString(text) {
			continue
		}
		cleaned = append(cleaned, text)
	}
	if len(cleaned) > limit {
		cleaned = cleaned[len(cleaned)-limit:]
	}
	return cleaned
}
