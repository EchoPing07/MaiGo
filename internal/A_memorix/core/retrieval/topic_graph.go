package retrieval

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
)

type TopicGraphOptions struct {
	ParagraphVectorStore TopicGraphVectorStore
	GraphVectorStore     TopicGraphVectorStore
	GraphStore           TopicGraphGraphStore
	MetadataStore        TopicGraphMetadataStore
	Encoder              TopicGraphEncoder
	SparseIndex          TopicGraphSparseIndex
	SnapshotProvider     TopicGraphSnapshotProvider
	Config               *TopicGraphConfig
}

type TopicGraphRetriever struct {
	paragraphVectorStore   TopicGraphVectorStore
	graphVectorStore       TopicGraphVectorStore
	graphStore             TopicGraphGraphStore
	metadataStore          TopicGraphMetadataStore
	encoder                TopicGraphEncoder
	sparseIndex            TopicGraphSparseIndex
	config                 TopicGraphConfig
	solver                 *TopicImportanceSolver
	snapshotProvider       TopicGraphSnapshotProvider
	customSnapshotProvider bool

	indexMu     sync.Mutex
	cachedIndex *TopicImportanceIndex
}

type topicGraphBatchVectorStore interface {
	SearchBatch(queries [][]float32, k int, filterDeleted bool, allowedIDs []string) ([][]string, [][]float64, error)
}

type topicGraphDirectFillStore interface {
	FillVectorsByIDs(ids []string, typedPrefix string, dst []float32, valid []bool, dimension int) error
}

type topicGraphDeconedAccStore interface {
	AccumulateDeconedWeightedByIDs(ids []string, weights []float32, topicCount int, coneShift []float32, outAcc []float32, outWeightSum []float64) error
}

func NewTopicGraphRetriever(opts TopicGraphOptions) (*TopicGraphRetriever, error) {
	if opts.ParagraphVectorStore == nil {
		return nil, fmt.Errorf("TopicGraphRetriever 缺少段落向量库")
	}
	if opts.MetadataStore == nil {
		return nil, fmt.Errorf("TopicGraphRetriever 缺少元数据库")
	}
	config := DefaultTopicGraphConfig()
	if opts.Config != nil {
		config = opts.Config.normalized()
	}
	graphVectorStore := opts.GraphVectorStore
	if graphVectorStore == nil {
		graphVectorStore = opts.ParagraphVectorStore
	}
	provider := opts.SnapshotProvider
	customProvider := provider != nil
	if provider == nil {
		provider = func() (GraphSnapshot, error) {
			return CaptureTopicGraphSnapshot(opts.GraphStore), nil
		}
	}
	return &TopicGraphRetriever{
		paragraphVectorStore:   opts.ParagraphVectorStore,
		graphVectorStore:       graphVectorStore,
		graphStore:             opts.GraphStore,
		metadataStore:          opts.MetadataStore,
		encoder:                opts.Encoder,
		sparseIndex:            opts.SparseIndex,
		config:                 config,
		solver:                 NewTopicImportanceSolver(&config),
		snapshotProvider:       provider,
		customSnapshotProvider: customProvider,
	}, nil
}

func (r *TopicGraphRetriever) computeCacheKey(graphRevision, nodeRevision int64) (topicIndexKey, error) {
	key := topicIndexKey{GraphRevision: graphRevision, NodeRevision: nodeRevision}
	if r.paragraphVectorStore != nil {
		key.ParagraphVectors = r.paragraphVectorStore.NumVectors()
	}
	if r.graphVectorStore != nil {
		key.GraphVectors = r.graphVectorStore.NumVectors()
	}
	rows, err := r.metadataStore.Query(`
        SELECT COUNT(*) AS cnt, COALESCE(MAX(updated_at), 0.0) AS max_upd
        FROM paragraphs
        WHERE (is_deleted IS NULL OR is_deleted = 0)`)
	if err != nil {
		return key, err
	}
	if len(rows) > 0 {
		key.ParagraphCount = rowInt(rows[0], "cnt")
		key.MaxUpdated = math.Round(rowFloat(rows[0], "max_upd")*1e4) / 1e4
	}
	return key, nil
}

func (r *TopicGraphRetriever) EnsureIndex(forceRebuild bool) (*TopicImportanceIndex, error) {
	r.indexMu.Lock()
	defer r.indexMu.Unlock()
	if !forceRebuild && r.cachedIndex != nil && !r.customSnapshotProvider && r.graphStore != nil {
		cacheKey, keyErr := r.computeCacheKey(r.graphStore.GraphRevision(), r.graphStore.NodeRevision())
		if keyErr != nil {
			return nil, keyErr
		}
		if r.cachedIndex.CacheKey == cacheKey {
			return r.cachedIndex, nil
		}
	}
	snapshot, err := r.snapshotProvider()
	if err != nil {
		return nil, err
	}
	cacheKey, err := r.computeCacheKey(snapshot.GraphRevision, snapshot.NodeRevision)
	if err != nil {
		return nil, err
	}
	if !forceRebuild && r.cachedIndex != nil && r.cachedIndex.CacheKey == cacheKey {
		return r.cachedIndex, nil
	}
	previousBuilds := 0
	if r.cachedIndex != nil {
		previousBuilds = r.cachedIndex.FullBuildCount
		if !forceRebuild {
			projected, projectErr := r.solver.ProjectIncremental(r.cachedIndex, r.paragraphVectorStore, r.graphVectorStore, snapshot, r.metadataStore, cacheKey)
			if projectErr != nil {
				return nil, projectErr
			}
			if projected != nil {
				r.cachedIndex = projected
				debug.FreeOSMemory()
				return projected, nil
			}
		}
	}
	index, err := r.solver.BuildIndex(r.paragraphVectorStore, r.graphVectorStore, snapshot, r.metadataStore, cacheKey, previousBuilds)
	if err != nil {
		return nil, err
	}
	r.cachedIndex = index
	debug.FreeOSMemory()
	return index, nil
}

func (r *TopicGraphRetriever) Retrieve(ctx context.Context, query string, topK int, scope *RetrievalScope) ([]RetrievalResult, error) {
	return r.RetrieveFromMessages(ctx, []string{query}, topK, scope)
}

func cleanTopicGraphMessages(messages []string, maxMessages int) []string {
	cleaned := make([]string, 0, len(messages))
	for _, raw := range messages {
		text := strings.TrimSpace(raw)
		if text == "" || topicPureNoisePattern.MatchString(text) || topicRepeatedLaugh.MatchString(text) {
			continue
		}
		cleaned = append(cleaned, text)
	}
	if len(cleaned) == 0 {
		return []string{}
	}
	limit := maxInt(1, maxMessages)
	if len(cleaned) > limit {
		cleaned = cleaned[len(cleaned)-limit:]
	}
	return cleaned
}

func (r *TopicGraphRetriever) RetrieveFromMessages(ctx context.Context, messages []string, topK int, scope *RetrievalScope) ([]RetrievalResult, error) {
	cleaned := cleanTopicGraphMessages(messages, r.config.MaxRecentMessages)
	if len(cleaned) == 0 || topK <= 0 {
		return []RetrievalResult{}, nil
	}
	if scope != nil && scope.Empty() {
		return []RetrievalResult{}, nil
	}
	if r.encoder == nil {
		return []RetrievalResult{}, fmt.Errorf("TopicGraphRetriever 缺少向量编码器")
	}
	texts := cleaned
	if prefix := r.config.QueryInstructionPrefix; prefix != "" {
		texts = make([]string, len(cleaned))
		for i, message := range cleaned {
			texts[i] = prefix + message
		}
	}
	encoded, err := r.encoder.EncodeBatch(ctx, texts)
	if err != nil {
		return nil, err
	}
	if len(encoded) != len(cleaned) {
		return nil, fmt.Errorf("消息编码数量不一致: %d/%d", len(encoded), len(cleaned))
	}
	dimension := 0
	if len(encoded) > 0 {
		dimension = len(encoded[0])
	}
	msgMatrix := newDenseMatrix(len(encoded), dimension)
	for i, vector := range encoded {
		if len(vector) != dimension {
			return nil, fmt.Errorf("消息向量维度不一致")
		}
		copy(msgMatrix.row(i), vector)
	}
	var allowed map[string]struct{}
	if scope != nil {
		if scope.ParagraphIDs == nil {
			allowed = map[string]struct{}{}
		} else {
			allowed = scope.ParagraphIDs
		}
	}
	return r.retrieveSync(ctx, cleaned, msgMatrix, topK, allowed)
}

type topicLiteralHit struct {
	node       int
	strength   float64
	patternLen int
}

type topicVectorNodeHit struct {
	node    int
	excess  float64
	zExcess float64
}

type topicVectorRelationHit struct {
	relation int
	excess   float64
	zExcess  float64
}

type topicParagraphHit struct {
	paragraph int
	excess    float64
	zValue    float64
}

type topicSparseCache struct {
	maxHit float64
	snr    float64
	hits   []map[string]any
}

type paragraphMetadata struct {
	content string
	meta    map[string]any
}

func (r *TopicGraphRetriever) retrieveSync(ctx context.Context, messages []string, msgMatrix *denseMatrix, topK int, allowed map[string]struct{}) ([]RetrievalResult, error) {
	index, err := r.EnsureIndex(false)
	if err != nil {
		return nil, err
	}
	if index.ParagraphCount() == 0 {
		return []RetrievalResult{}, nil
	}
	if msgMatrix.rows == 0 || index.Dimension == 0 {
		return []RetrievalResult{}, nil
	}
	if msgMatrix.cols != index.Dimension {
		return nil, fmt.Errorf("消息向量维度 (%d) 与索引维度 (%d) 不一致", msgMatrix.cols, index.Dimension)
	}
	msgVecs := msgMatrix.clone()
	_, validMsgs := l2NormalizeRows(msgVecs)
	anyValid := false
	for _, valid := range validMsgs {
		if valid {
			anyValid = true
			break
		}
	}
	if !anyValid {
		return []RetrievalResult{}, nil
	}
	numMsgs := len(messages)
	numNodes := len(index.NodeNames)
	numRelations := len(index.RelationHashes)
	cslsW := r.config.CSLSDebiasWeight

	paraMu, paraSigma := estimateQueryNullDistribution(msgVecs, index.ParaProbeVectors, index.FallbackParaNull, index.ParaProbeCSLSBias, cslsW)
	entityMu, entitySigma := estimateQueryNullDistribution(msgVecs, index.EntityProbeVectors, index.FallbackEntityNull, index.EntityProbeCSLSBias, cslsW)
	relationMu, relationSigma := estimateQueryNullDistribution(msgVecs, index.RelationProbeVectors, index.FallbackRelationNull, index.RelationProbeCSLSBias, cslsW)

	evtScale := r.config.EVTNoiseScale
	evtAlpha := r.config.EVTFalseAlarmAlpha
	paraZFloor := math.Max(1.35, index.ParaTailFactor*evtNoiseCeiling(maxInt(1, index.ParagraphCount()), evtScale*0.96, numMsgs, maxInt(8, index.ParaProbeVectors.rows), evtAlpha))
	entityZFloor := math.Max(1.45, index.EntityTailFactor*evtNoiseCeiling(maxInt(1, numNodes), evtScale, numMsgs, maxInt(8, index.EntityProbeVectors.rows), evtAlpha))
	relationZFloor := math.Max(1.45, index.RelationTailFactor*evtNoiseCeiling(maxInt(1, numRelations), evtScale, numMsgs, maxInt(8, index.RelationProbeVectors.rows), evtAlpha))

	candidateParagraphK := maxInt(topK*2, r.config.CandidateParagraphTopK)
	candidateGraphK := maxInt(48, r.config.CandidateGraphTopK)
	sparseEnabled := r.sparseIndex != nil && r.config.SparseWeight > 0
	allowedSorted := sortedKeysFromSet(allowed)

	msgLit := make([][]topicLiteralHit, numMsgs)
	msgVecNodes := make([][]topicVectorNodeHit, numMsgs)
	msgVecRelations := make([][]topicVectorRelationHit, numMsgs)
	msgParagraphHits := make([][]topicParagraphHit, numMsgs)
	sparseCache := make([]topicSparseCache, numMsgs)
	msgSalience := make([]float64, numMsgs)

	// 批量检索全部有效消息，将多条消息的多次全库扫盘合并为单次批量扫描
	validMsgIdx := make([]int, 0, numMsgs)
	validQueries := make([][]float32, 0, numMsgs)
	for m := 0; m < numMsgs; m++ {
		if validMsgs[m] {
			validMsgIdx = append(validMsgIdx, m)
			validQueries = append(validQueries, msgVecs.row(m))
		}
	}
	var batchedGraphIDs [][]string
	var batchedGraphScores [][]float64
	if r.graphVectorStore != nil && r.graphVectorStore.NumVectors() > 0 && len(validQueries) > 0 {
		if batchStore, ok := r.graphVectorStore.(topicGraphBatchVectorStore); ok {
			idsBatch, scoresBatch, searchErr := batchStore.SearchBatch(validQueries, candidateGraphK, true, nil)
			if searchErr != nil {
				return nil, searchErr
			}
			batchedGraphIDs = make([][]string, numMsgs)
			batchedGraphScores = make([][]float64, numMsgs)
			for i, m := range validMsgIdx {
				batchedGraphIDs[m] = idsBatch[i]
				batchedGraphScores[m] = scoresBatch[i]
			}
		}
	}
	var batchedParaIDs [][]string
	var batchedParaScores [][]float64
	if r.paragraphVectorStore.NumVectors() > 0 && len(validQueries) > 0 {
		if batchStore, ok := r.paragraphVectorStore.(topicGraphBatchVectorStore); ok {
			idsBatch, scoresBatch, searchErr := batchStore.SearchBatch(validQueries, candidateParagraphK, true, allowedSorted)
			if searchErr != nil {
				return nil, searchErr
			}
			batchedParaIDs = make([][]string, numMsgs)
			batchedParaScores = make([][]float64, numMsgs)
			for i, m := range validMsgIdx {
				batchedParaIDs[m] = idsBatch[i]
				batchedParaScores[m] = scoresBatch[i]
			}
		}
	}

	for m := 0; m < numMsgs; m++ {
		if !validMsgs[m] {
			continue
		}
		text := messages[m]
		qVec := msgVecs.row(m)
		entMu, entSig := float64(entityMu[m]), math.Max(float64(entitySigma[m]), 1e-8)
		relMu, relSig := float64(relationMu[m]), math.Max(float64(relationSigma[m]), 1e-8)
		parMu, parSig := float64(paraMu[m]), math.Max(float64(paraSigma[m]), 1e-8)

		bestLiteral := 0.0
		if index.LiteralMatcher != nil && len(index.PatternToNodes) > 0 {
			matched := index.LiteralMatcher.find(strings.ToLower(text))
			matchedPatterns := len(matched)
			maxPatternLen := 0
			for pattern, count := range matched {
				patternLen := len([]rune(pattern))
				if patternLen > maxPatternLen {
					maxPatternLen = patternLen
				}
				for _, node := range index.PatternToNodes[pattern] {
					lengthFactor := math.Min(1.35, 0.62+0.16*float64(patternLen))
					strength := lengthFactor * float64(index.NodeIDF[node]) * (1.0 + 0.12*math.Log(float64(count)))
					msgLit[m] = append(msgLit[m], topicLiteralHit{node: node, strength: strength, patternLen: patternLen})
					var contribution float64
					if patternLen >= 3 || matchedPatterns >= 2 {
						contribution = math.Min(1.0, (strength-0.85)/1.85)
					} else {
						contribution = math.Min(0.28, math.Max(0, (strength-1.35)/3.0))
					}
					if contribution > bestLiteral {
						bestLiteral = math.Max(0, contribution)
					}
				}
			}
		}

		bestGraphZ := 0.0
		if r.graphVectorStore != nil && r.graphVectorStore.NumVectors() > 0 {
			var ids []string
			var scores []float64
			if batchedGraphIDs != nil {
				ids, scores = batchedGraphIDs[m], batchedGraphScores[m]
			} else {
				var searchErr error
				ids, scores, searchErr = r.graphVectorStore.Search(qVec, candidateGraphK, true, nil)
				if searchErr != nil {
					return nil, searchErr
				}
			}
			for position, id := range ids {
				raw := 0.0
				if position < len(scores) {
					raw = scores[position]
				}
				isEntity := false
				itemIndex := -1
				switch {
				case strings.HasPrefix(id, "entity:"):
					if mapped, ok := index.NodeHashToIdx[strings.TrimPrefix(id, "entity:")]; ok {
						itemIndex = mapped
						isEntity = true
					}
				case strings.HasPrefix(id, "relation:"):
					if mapped, ok := index.RelHashToIdx[strings.TrimPrefix(id, "relation:")]; ok {
						itemIndex = mapped
					}
				default:
					if mapped, ok := index.NodeHashToIdx[id]; ok {
						itemIndex = mapped
						isEntity = true
					} else if mapped, ok := index.RelHashToIdx[id]; ok {
						itemIndex = mapped
					}
				}
				if itemIndex < 0 {
					continue
				}
				if isEntity {
					adjacent := raw - cslsW*float64(index.NodeCSLSBias[itemIndex])
					zValue := (adjacent - entMu) / entSig
					if zValue <= entityZFloor {
						continue
					}
					excess := math.Max(0, (adjacent-math.Max(0, entMu))/math.Max(0.12, 1-math.Max(0, entMu)))
					zExcess := zValue - entityZFloor
					if zExcess > bestGraphZ {
						bestGraphZ = zExcess
					}
					msgVecNodes[m] = append(msgVecNodes[m], topicVectorNodeHit{node: itemIndex, excess: excess, zExcess: zExcess})
				} else {
					adjacent := raw - cslsW*float64(index.RelationCSLSBias[itemIndex])
					zValue := (adjacent - relMu) / relSig
					if zValue <= relationZFloor {
						continue
					}
					excess := math.Max(0, (adjacent-math.Max(0, relMu))/math.Max(0.12, 1-math.Max(0, relMu)))
					zExcess := zValue - relationZFloor
					if zExcess > bestGraphZ {
						bestGraphZ = zExcess
					}
					msgVecRelations[m] = append(msgVecRelations[m], topicVectorRelationHit{relation: itemIndex, excess: excess, zExcess: zExcess})
				}
			}
		}

		bestParagraphZ := 0.0
		if r.paragraphVectorStore.NumVectors() > 0 {
			var ids []string
			var scores []float64
			if batchedParaIDs != nil {
				ids, scores = batchedParaIDs[m], batchedParaScores[m]
			} else {
				var searchErr error
				ids, scores, searchErr = r.paragraphVectorStore.Search(qVec, candidateParagraphK, true, allowedSorted)
				if searchErr != nil {
					return nil, searchErr
				}
			}
			for position, id := range ids {
				paragraphIndex, ok := index.ParagraphHashToIdx[id]
				if !ok {
					continue
				}
				raw := 0.0
				if position < len(scores) {
					raw = scores[position]
				}
				adjacent := raw - cslsW*float64(index.ParagraphCSLSBias[paragraphIndex])
				zValue := (adjacent - parMu) / parSig
				if zValue <= paraZFloor {
					continue
				}
				excess := math.Max(0, (adjacent-math.Max(0, parMu))/math.Max(0.12, 1-math.Max(0, parMu)))
				zExcess := math.Max(0, zValue-paraZFloor)
				if zExcess > bestParagraphZ {
					bestParagraphZ = zExcess
				}
				msgParagraphHits[m] = append(msgParagraphHits[m], topicParagraphHit{paragraph: paragraphIndex, excess: excess, zValue: zValue})
			}
		}

		sparseSalience := 0.0
		if sparseEnabled {
			hits := r.sparseIndex.Search(text, maxInt(32, topK*3), allowedSorted)
			if len(hits) > 0 {
				scores := make([]float64, 0, len(hits))
				for _, hit := range hits {
					value, _ := numericValue(hit["score"])
					scores = append(scores, math.Max(0, value))
				}
				maxHit := 0.0
				for _, value := range scores {
					if value > maxHit {
						maxHit = value
					}
				}
				if maxHit > 1e-6 {
					medianHit := 0.0
					if len(scores) >= 4 {
						medianHit = median(scores)
					}
					snrGap := math.Max(0, maxHit-math.Max(1.25, 1.45*medianHit))
					snr := math.Min(1.0, snrGap/2.20)
					sparseCache[m] = topicSparseCache{maxHit: maxHit, snr: snr, hits: hits}
					sparseSalience = 0.82 * snr
				}
			}
		}

		graphSalience := 0.0
		if bestGraphZ > 0 {
			graphSalience = bestGraphZ / (bestGraphZ + 1.50)
		}
		paragraphSalience := 0.0
		if bestParagraphZ > 0 {
			paragraphSalience = 0.80 * (bestParagraphZ / (bestParagraphZ + 1.60))
		}
		msgSalience[m] = math.Max(bestLiteral, math.Max(graphSalience, math.Max(paragraphSalience, sparseSalience)))
	}

	recencyPrior := make([]float64, numMsgs)
	for i := 0; i < numMsgs; i++ {
		prior := (1.0 - r.config.RecencyTieBreakStrength) + r.config.RecencyTieBreakStrength*math.Pow(r.config.RecencyDecay, float64(numMsgs-1-i))
		if validMsgs[i] {
			recencyPrior[i] = prior
		}
	}
	maxSalience := 0.0
	for _, value := range msgSalience {
		if value > maxSalience {
			maxSalience = value
		}
	}
	if maxSalience <= 0 {
		return []RetrievalResult{}, nil
	}
	msgWeights := make([]float64, numMsgs)
	maxWeight := 0.0
	if maxSalience > 0.08 {
		relative := make([]float64, numMsgs)
		for i := range msgSalience {
			relative[i] = msgSalience[i] / maxSalience
			weight := relative[i] * recencyPrior[i]
			if relative[i] < 0.22 {
				weight *= 0.05
			}
			msgWeights[i] = weight
			if weight > maxWeight {
				maxWeight = weight
			}
		}
		latest := -1
		for i := numMsgs - 1; i >= 0; i-- {
			if validMsgs[i] {
				latest = i
				break
			}
		}
		if latest >= 1 && len(msgLit[latest]) == 0 && msgSalience[latest] < 0.25*maxSalience &&
			relative[latest-1] >= 0.45 && len([]rune(messages[latest])) <= 12 {
			candidate := 0.36 * maxWeight
			if candidate > msgWeights[latest] {
				msgWeights[latest] = candidate
			}
		}
	} else {
		for i := range msgWeights {
			msgWeights[i] = 0.30 * recencyPrior[i]
			if msgWeights[i] > maxWeight {
				maxWeight = msgWeights[i]
			}
		}
	}
	if maxWeight > 1e-8 {
		for i := range msgWeights {
			msgWeights[i] /= maxWeight
		}
	}

	windowVec := make([]float32, index.Dimension)
	for i := 0; i < numMsgs; i++ {
		if msgWeights[i] == 0 {
			continue
		}
		row := msgVecs.row(i)
		for j := range windowVec {
			windowVec[j] += float32(msgWeights[i]) * row[j]
		}
	}
	windowNorm := normalizeVector(windowVec)

	nodeSeed := make([]float64, numNodes)
	directRelationScores := make([]float64, numRelations)
	peakLiteralConfidence := 0.0
	peakGraphZExcess := 0.0
	peakParagraphZExcess := 0.0

	for m := 0; m < numMsgs; m++ {
		weight := msgWeights[m]
		if weight <= 0.02 {
			continue
		}
		hasCorroboration := len(msgVecNodes[m]) > 0 || len(msgVecRelations[m]) > 0 ||
			sparseCache[m].snr > 0.10 || len(msgLit[m]) >= 2
		for _, hit := range msgLit[m] {
			scale := 1.0
			if !(hit.patternLen >= 3 || hasCorroboration) {
				scale = 0.16
			}
			score := weight * hit.strength * scale
			if score > nodeSeed[hit.node] {
				nodeSeed[hit.node] = score
			}
			confidence := math.Min(1.0, (hit.strength/2.05)*scale) * weight
			if confidence > peakLiteralConfidence {
				peakLiteralConfidence = confidence
			}
		}
		for _, hit := range msgVecNodes[m] {
			strength := weight * hit.excess * (hit.zExcess / (hit.zExcess + 1.40)) * float64(index.NodeIDF[hit.node])
			if strength > nodeSeed[hit.node] {
				nodeSeed[hit.node] = strength
			}
			if weight*hit.zExcess > peakGraphZExcess {
				peakGraphZExcess = weight * hit.zExcess
			}
		}
		for _, hit := range msgVecRelations[m] {
			strength := weight * hit.excess * (hit.zExcess / (hit.zExcess + 1.30)) * float64(index.RelationWeights[hit.relation])
			if strength > directRelationScores[hit.relation] {
				directRelationScores[hit.relation] = strength
			}
			if weight*hit.zExcess > peakGraphZExcess {
				peakGraphZExcess = weight * hit.zExcess
			}
			endpoints := index.RelationEndpoints[hit.relation]
			if endpoints[0] >= 0 {
				value := 0.72 * strength * float64(index.NodeIDF[endpoints[0]])
				if value > nodeSeed[endpoints[0]] {
					nodeSeed[endpoints[0]] = value
				}
			}
			if endpoints[1] >= 0 {
				value := 0.72 * strength * float64(index.NodeIDF[endpoints[1]])
				if value > nodeSeed[endpoints[1]] {
					nodeSeed[endpoints[1]] = value
				}
			}
		}
	}

	if numMsgs > 1 && numRelations > 0 && r.graphVectorStore != nil && r.graphVectorStore.NumVectors() > 0 {
		winMu, winSigma := estimateQueryNullDistribution(denseRowMatrix(windowNorm), index.RelationProbeVectors, index.FallbackRelationNull, index.RelationProbeCSLSBias, cslsW)
		ids, scores, searchErr := r.graphVectorStore.Search(windowNorm, minInt(48, candidateGraphK), true, nil)
		if searchErr != nil {
			return nil, searchErr
		}
		for position, id := range ids {
			if !strings.HasPrefix(id, "relation:") {
				continue
			}
			relationIndex, ok := index.RelHashToIdx[strings.TrimPrefix(id, "relation:")]
			if !ok {
				continue
			}
			raw := 0.0
			if position < len(scores) {
				raw = scores[position]
			}
			adjacent := raw - cslsW*float64(index.RelationCSLSBias[relationIndex])
			zValue := (adjacent - float64(winMu[0])) / math.Max(float64(winSigma[0]), 1e-8)
			if zValue <= relationZFloor {
				continue
			}
			zExcess := zValue - relationZFloor
			excess := math.Max(0, (adjacent-math.Max(0, float64(winMu[0])))/math.Max(0.12, 1-math.Max(0, float64(winMu[0]))))
			value := 0.65 * excess * (zExcess / (zExcess + 1.30)) * float64(index.RelationWeights[relationIndex])
			if value > directRelationScores[relationIndex] {
				directRelationScores[relationIndex] = value
			}
			if 0.75*zExcess > peakGraphZExcess {
				peakGraphZExcess = 0.75 * zExcess
			}
		}
	}

	maxSeed := 0.0
	for _, value := range nodeSeed {
		if value > maxSeed {
			maxSeed = value
		}
	}
	nodeSeedNorm := make([]float64, numNodes)
	if maxSeed > 1e-8 {
		for i := range nodeSeed {
			nodeSeedNorm[i] = nodeSeed[i] / maxSeed
		}
	}

	topicEnabled := r.config.TopicGateStrength > 0 || r.config.TopicModulationStrength > 0 || r.config.TopicPriorBoostWeight > 0
	topicCount := index.TopicCount
	activeTopics := make([]int, 0)
	activeTopicWeights := make([]float64, topicCount)
	topicConfidence := 0.0
	if topicEnabled && topicCount > 0 {
		residual := msgVecs.clone()
		for i := 0; i < residual.rows; i++ {
			row := residual.row(i)
			for j := range row {
				row[j] -= index.QueryConeShift[j]
			}
		}
		l2NormalizeRows(residual)
		rawTopic := residual.multiply(index.TopicQueryCentroids.transpose())
		excessTopic := newDenseMatrix(rawTopic.rows, rawTopic.cols)
		for i := 0; i < rawTopic.rows; i++ {
			if topicCount > 1 {
				values := make([]float64, topicCount)
				for j := 0; j < topicCount; j++ {
					values[j] = float64(rawTopic.at(i, j))
				}
				base := math.Max(0, math.Min(0.88, median(values)))
				for j, value := range values {
					excessTopic.set(i, j, float32(math.Max(0, (value-base)/math.Max(0.12, 1-base))))
				}
			} else {
				excessTopic.set(i, 0, float32(math.Max(0, float64(rawTopic.at(i, 0)))))
			}
		}
		semanticTopicScore := make([]float64, topicCount)
		for i := 0; i < numMsgs; i++ {
			for j := 0; j < topicCount; j++ {
				value := float64(excessTopic.at(i, j)) * msgWeights[i]
				if value > semanticTopicScore[j] {
					semanticTopicScore[j] = value
				}
			}
		}
		rawTopicScore := semanticTopicScore
		if numNodes > 0 && maxSeed > 1e-8 {
			mass := make([]float64, numNodes)
			sum := 0.0
			for i, value := range nodeSeedNorm {
				mass[i] = value
				sum += value
			}
			for i := range mass {
				if sum > 1e-8 {
					mass[i] /= sum
				}
			}
			rawTopicScore = make([]float64, topicCount)
			for j := 0; j < topicCount; j++ {
				value := 0.0
				for i := 0; i < numNodes; i++ {
					value += mass[i] * float64(index.NodeTopicImportance.at(i, j))
				}
				rawTopicScore[j] = 0.28*semanticTopicScore[j] + 0.72*value
			}
		}
		order := make([]int, topicCount)
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(i, j int) bool { return rawTopicScore[order[i]] > rawTopicScore[order[j]] })
		maxScore := rawTopicScore[order[0]]
		margin := maxScore
		if len(order) >= 2 {
			margin = maxScore - rawTopicScore[order[1]]
		}
		topicConfidence = math.Min(1.0, 0.55*(maxScore/0.28)+0.45*(margin/0.14))
		topM := minInt(r.config.ActiveTopTopics, maxInt(1, (topicCount+1)/2))
		selected := order[:minInt(topM, len(order))]
		temp := math.Max(1e-3, r.config.TopicRoutingTemperature)
		maxSelected := rawTopicScore[selected[0]]
		expWeights := make([]float64, len(selected))
		sum := 0.0
		for i, topic := range selected {
			shifted := (rawTopicScore[topic] - maxSelected) / temp
			shifted = math.Max(-30, math.Min(0, shifted))
			expWeights[i] = math.Exp(shifted)
			sum += expWeights[i]
		}
		if sum < 1e-8 {
			sum = 1e-8
		}
		for i, topic := range selected {
			activeTopics = append(activeTopics, topic)
			activeTopicWeights[topic] = expWeights[i] / sum
		}
	}

	nodeConnectivity := make([]float64, numNodes)
	if numNodes > 0 && maxSeed > 1e-8 {
		gateEta := r.config.TopicGateStrength * topicConfidence
		topicGate := make([]float64, numNodes)
		if topicEnabled && topicCount > 0 && gateEta > 0 {
			for i := 0; i < numNodes; i++ {
				activeImportance := 0.0
				for _, topic := range activeTopics {
					activeImportance += float64(index.NodeTopicImportance.at(i, topic)) * activeTopicWeights[topic]
				}
				topicGate[i] = (1.0 - gateEta) + gateEta*activeImportance
			}
		} else {
			for i := range topicGate {
				topicGate[i] = 1
			}
		}
		if index.NormPropagation.nnz() > 0 {
			seedVec := make([]float32, numNodes)
			for i := range seedVec {
				seedVec[i] = float32(nodeSeedNorm[i])
			}
			hop1 := index.NormPropagation.mulVector(seedVec)
			for i := range hop1 {
				hop1[i] = float32(float64(hop1[i]) * topicGate[i])
			}
			hop2 := index.NormPropagation.mulVector(hop1)
			for i := 0; i < numNodes; i++ {
				nodeConnectivity[i] = nodeSeedNorm[i] + r.config.Hop1Decay*float64(hop1[i]) + r.config.Hop2Decay*float64(hop2[i]*float32(topicGate[i]))
			}
		} else {
			for i := 0; i < numNodes; i++ {
				nodeConnectivity[i] = nodeSeedNorm[i] * topicGate[i]
			}
		}
	}

	paragraphCount := index.ParagraphCount()
	rawSemantic := make([]float64, paragraphCount)
	for m := 0; m < numMsgs; m++ {
		weight := msgWeights[m]
		if weight <= 0.02 {
			continue
		}
		for _, hit := range msgParagraphHits[m] {
			value := weight * hit.excess
			if value > rawSemantic[hit.paragraph] {
				rawSemantic[hit.paragraph] = value
			}
			zExcess := math.Max(0, hit.zValue-paraZFloor) * weight
			if zExcess > peakParagraphZExcess {
				peakParagraphZExcess = zExcess
			}
		}
	}

	rawDirectRelationParagraph := make([]float64, paragraphCount)
	if numRelations > 0 && index.ParagraphRelationMatrix.nnz() > 0 {
		hasDirect := false
		for _, value := range directRelationScores {
			if value > 0 {
				hasDirect = true
				break
			}
		}
		if hasDirect {
			for p := 0; p < paragraphCount; p++ {
				best, extra := 0.0, 0.0
				for _, grounding := range index.ParagraphRelationLists[p] {
					value := directRelationScores[grounding.relation] * float64(grounding.weight)
					if value <= 0 {
						continue
					}
					if value > best {
						extra += best
						best = value
					} else {
						extra += value
					}
				}
				if best > 0 {
					rawDirectRelationParagraph[p] = best + 0.15*extra
				}
			}
		}
	}

	rawDiffusion := make([]float64, paragraphCount)
	hasConnectivity := false
	for _, value := range nodeConnectivity {
		if value > 0 {
			hasConnectivity = true
			break
		}
	}
	if numNodes > 0 && index.ParagraphNodeMatrix.nnz() > 0 && hasConnectivity {
		connectivity := make([]float32, numNodes)
		for i := range connectivity {
			connectivity[i] = float32(nodeConnectivity[i])
		}
		diffused := index.ParagraphNodeMatrix.mulVector(connectivity)
		for i := 0; i < paragraphCount; i++ {
			rawDiffusion[i] += float64(diffused[i])
		}
	}

	inducedRelations := make([]float64, numRelations)
	if numRelations > 0 && numNodes > 0 && hasConnectivity {
		for r := 0; r < numRelations; r++ {
			endpoints := index.RelationEndpoints[r]
			uConn, vConn := 0.0, 0.0
			if endpoints[0] >= 0 {
				uConn = nodeConnectivity[endpoints[0]]
			}
			if endpoints[1] >= 0 {
				vConn = nodeConnectivity[endpoints[1]]
			}
			bonus := 0.45
			if uConn > 1e-4 && vConn > 1e-4 {
				bonus = 1.15
			}
			inducedRelations[r] = 0.5 * (uConn + vConn) * bonus * float64(index.RelationWeights[r])
		}
		if index.ParagraphRelationMatrix.nnz() > 0 {
			induced := make([]float32, numRelations)
			for i := range induced {
				induced[i] = float32(inducedRelations[i])
			}
			diffused := index.ParagraphRelationMatrix.mulVector(induced)
			for i := 0; i < paragraphCount; i++ {
				rawDiffusion[i] += 0.45 * float64(diffused[i])
			}
		}
	}

	maxDirect := 0.0
	for _, value := range directRelationScores {
		if value > maxDirect {
			maxDirect = value
		}
	}
	maxInduced := 0.0
	for _, value := range inducedRelations {
		if value > maxInduced {
			maxInduced = value
		}
	}
	relationReach := make([]float64, numRelations)
	for r := 0; r < numRelations; r++ {
		directNorm, inducedNorm := 0.0, 0.0
		if maxDirect > 1e-8 {
			directNorm = directRelationScores[r] / maxDirect
		}
		if maxInduced > 1e-8 {
			inducedNorm = inducedRelations[r] / maxInduced
		}
		relationReach[r] = math.Max(directNorm, 0.65*inducedNorm)
	}

	rawSparse := make([]float64, paragraphCount)
	peakSparseConfidence := 0.0
	if sparseEnabled {
		for m := 0; m < numMsgs; m++ {
			weight := msgWeights[m]
			if weight < 0.22 {
				continue
			}
			cache := sparseCache[m]
			if cache.snr <= 1e-6 || cache.maxHit <= 1e-6 || len(cache.hits) == 0 {
				continue
			}
			if weight*cache.snr > peakSparseConfidence {
				peakSparseConfidence = weight * cache.snr
			}
			for _, hit := range cache.hits {
				pIdx, ok := index.ParagraphHashToIdx[fmt.Sprint(hit["hash"])]
				if !ok {
					continue
				}
				hitVal, _ := numericValue(hit["score"])
				normalized := (math.Max(0, hitVal) / cache.maxHit) * cache.snr
				weighted := weight * normalized
				if weighted > rawSparse[pIdx] {
					rawSparse[pIdx] = weighted + 0.15*rawSparse[pIdx]
				} else {
					rawSparse[pIdx] += 0.15 * weighted
				}
			}
		}
	}

	paragraphTopicScores := make([]float64, paragraphCount)
	if topicEnabled && topicCount > 0 {
		for p := 0; p < paragraphCount; p++ {
			value := 0.0
			for _, topic := range activeTopics {
				value += float64(index.ParagraphTopicImportance.at(p, topic)) * activeTopicWeights[topic]
			}
			paragraphTopicScores[p] = value
		}
	}

	if allowed != nil {
		allowedCount := 0
		for p, hash := range index.ParagraphHashes {
			if _, ok := allowed[hash]; ok {
				allowedCount++
				continue
			}
			rawSemantic[p] = 0
			rawDirectRelationParagraph[p] = 0
			rawDiffusion[p] = 0
			rawSparse[p] = 0
			paragraphTopicScores[p] = 0
		}
		if allowedCount == 0 {
			return []RetrievalResult{}, nil
		}
	}

	semanticPeak := 0.0
	if peakParagraphZExcess > 0 {
		semanticPeak = peakParagraphZExcess / (peakParagraphZExcess + 1.65)
	}
	relationPeak := 0.0
	if peakGraphZExcess > 0 {
		relationPeak = peakGraphZExcess / (peakGraphZExcess + 1.75)
	}
	diffusionPeak := math.Max(peakLiteralConfidence, relationPeak)
	calibratedSemantic := calibrateEVTChannel(rawSemantic, semanticPeak)
	calibratedRelation := calibrateEVTChannel(rawDirectRelationParagraph, relationPeak)
	calibratedDiffusion := calibrateEVTChannel(rawDiffusion, diffusionPeak)
	calibratedConnectivity := calibratedDiffusion
	rawConnectivity := rawDiffusion
	if anyPositive(calibratedRelation) {
		calibratedConnectivity = make([]float64, paragraphCount)
		rawConnectivity = make([]float64, paragraphCount)
		for i := 0; i < paragraphCount; i++ {
			calibratedConnectivity[i] = 0.55*calibratedRelation[i] + 0.45*calibratedDiffusion[i]
			rawConnectivity[i] = rawDirectRelationParagraph[i] + 0.55*rawDiffusion[i]
		}
	}
	calibratedSparse := calibrateEVTChannel(rawSparse, peakSparseConfidence)

	semanticWeight := r.config.SemanticWeight
	connectivityWeight := r.config.GraphConnectivityWeight
	sparseWeight := r.config.SparseWeight * peakSparseConfidence
	weightSum := math.Max(1e-6, semanticWeight+connectivityWeight+sparseWeight)
	baseScores := make([]float64, paragraphCount)
	for i := 0; i < paragraphCount; i++ {
		base := (semanticWeight*calibratedSemantic[i] + connectivityWeight*calibratedConnectivity[i] + sparseWeight*calibratedSparse[i]) / weightSum
		freshness := 1.0
		if i < len(index.ParagraphFreshness) {
			freshness = 0.94 + 0.06*float64(index.ParagraphFreshness[i])
		}
		baseScores[i] = base * freshness
	}
	if maxValue(baseScores) < r.config.QueryTriggerThreshold {
		return []RetrievalResult{}, nil
	}
	finalScores := baseScores
	if topicEnabled {
		modulation := r.config.TopicModulationStrength * topicConfidence
		finalScores = make([]float64, paragraphCount)
		for i := 0; i < paragraphCount; i++ {
			modulator := (1.0 - modulation) + modulation*paragraphTopicScores[i]
			evidenceGate := 0.0
			if calibratedConnectivity[i] > 0.05 || calibratedSemantic[i] > 0.14 || calibratedSparse[i] > 0.18 {
				evidenceGate = 1.0
			}
			boost := r.config.TopicPriorBoostWeight * topicConfidence * paragraphTopicScores[i] * evidenceGate
			finalScores[i] = baseScores[i]*modulator + boost
		}
	}
	if maxValue(finalScores) < r.config.MinRelevanceScore {
		return []RetrievalResult{}, nil
	}
	order := make([]int, paragraphCount)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return finalScores[order[i]] > finalScores[order[j]] })
	winners := make([]int, 0, topK)
	for _, indexValue := range order {
		if finalScores[indexValue] < r.config.MinRelevanceScore {
			break
		}
		winners = append(winners, indexValue)
		if len(winners) >= topK {
			break
		}
	}
	if len(winners) == 0 {
		return []RetrievalResult{}, nil
	}
	winnersHashes := make([]string, len(winners))
	for i, winner := range winners {
		winnersHashes[i] = index.ParagraphHashes[winner]
	}
	fetched, err := r.fetchParagraphMetadata(ctx, winnersHashes)
	if err != nil {
		return nil, err
	}
	topicRouting := make([]map[string]any, 0, len(activeTopics))
	for _, topic := range activeTopics {
		entities := []string{}
		if topic < len(index.TopicSummaries) {
			entities = append(entities, index.TopicSummaries[topic].TopEntities...)
			if len(entities) > 4 {
				entities = entities[:4]
			}
		}
		topicRouting = append(topicRouting, map[string]any{
			"topic_id": topic, "weight": roundTo(activeTopicWeights[topic], 4), "top_entities": entities,
		})
	}
	results := make([]RetrievalResult, 0, len(winners))
	for _, paragraphIndex := range winners {
		hash := index.ParagraphHashes[paragraphIndex]
		row := fetched[hash]
		evidence := make([]map[string]any, 0)
		for _, grounding := range index.ParagraphRelationLists[paragraphIndex] {
			score := relationReach[grounding.relation] * float64(grounding.weight)
			if score >= 0.22 {
				evidence = append(evidence, map[string]any{
					"type": "relation", "hash": index.RelationHashes[grounding.relation], "score": roundTo(score, 6),
				})
			}
		}
		sort.SliceStable(evidence, func(i, j int) bool {
			left, _ := numericValue(evidence[i]["score"])
			right, _ := numericValue(evidence[j]["score"])
			return left > right
		})
		if len(evidence) > 4 {
			evidence = evidence[:4]
		}
		meta := row.meta
		if meta == nil {
			meta = map[string]any{}
		}
		meta["evidence_items"] = evidence
		meta["topic_routing"] = topicRouting
		meta["score_breakdown"] = map[string]any{
			"final":                       roundTo(finalScores[paragraphIndex], 6),
			"semantic":                    roundTo(calibratedSemantic[paragraphIndex], 6),
			"semantic_raw":                roundTo(rawSemantic[paragraphIndex], 6),
			"graph_evidence":              roundTo(calibratedConnectivity[paragraphIndex], 6),
			"graph_connectivity_raw":      roundTo(rawConnectivity[paragraphIndex], 6),
			"sparse":                      roundTo(calibratedSparse[paragraphIndex], 6),
			"topic_importance":            roundTo(paragraphTopicScores[paragraphIndex], 6),
			"freshness":                   roundTo(float64(index.ParagraphFreshness[paragraphIndex]), 6),
			"topic_activation_confidence": roundTo(topicConfidence, 6),
		}
		source := "topic_semantic"
		if calibratedConnectivity[paragraphIndex] > 0 {
			source = "topic_graph_fusion"
		}
		results = append(results, RetrievalResult{
			HashValue: hash, Content: row.content, Score: finalScores[paragraphIndex],
			ResultType: "paragraph", Source: source, Metadata: meta,
		})
	}
	return results, nil
}

func (index *TopicImportanceIndex) ParagraphCount() int { return len(index.ParagraphHashes) }

func denseRowMatrix(values []float32) *denseMatrix {
	matrix := newDenseMatrix(1, len(values))
	copy(matrix.data, values)
	return matrix
}

func sortedKeysFromSet(values map[string]struct{}) []string {
	if values == nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func calibrateEVTChannel(scores []float64, peakConfidence float64) []float64 {
	out := make([]float64, len(scores))
	if len(scores) == 0 || peakConfidence <= 1e-6 {
		return out
	}
	maximum := 0.0
	for _, value := range scores {
		if value > maximum {
			maximum = value
		}
	}
	if maximum <= 1e-8 {
		return out
	}
	for i, value := range scores {
		relative := math.Max(0, math.Min(1, value/maximum))
		out[i] = relative * peakConfidence
	}
	return out
}

func anyPositive(values []float64) bool {
	for _, value := range values {
		if value > 0 {
			return true
		}
	}
	return false
}

func maxValue(values []float64) float64 {
	maximum := 0.0
	for _, value := range values {
		if value > maximum {
			maximum = value
		}
	}
	return maximum
}

func roundTo(value float64, digits int) float64 {
	factor := math.Pow(10, float64(digits))
	return math.Round(value*factor) / factor
}

func (r *TopicGraphRetriever) fetchParagraphMetadata(ctx context.Context, hashes []string) (map[string]paragraphMetadata, error) {
	out := make(map[string]paragraphMetadata, len(hashes))
	if len(hashes) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(hashes))
	args := make([]any, len(hashes))
	for i, hash := range hashes {
		placeholders[i] = "?"
		args[i] = hash
	}
	rows, err := r.metadataStore.Query(
		"SELECT hash, content, source, metadata, knowledge_type FROM paragraphs WHERE hash IN ("+strings.Join(placeholders, ",")+")",
		args...)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		hash := strings.TrimSpace(rowString(row, "hash"))
		meta := coerceTopicMetadata(row["metadata"])
		if source := rowString(row, "source"); source != "" {
			if _, ok := meta["source"]; !ok {
				meta["source"] = source
			}
		}
		if knowledgeType := rowString(row, "knowledge_type"); knowledgeType != "" {
			if _, ok := meta["knowledge_type"]; !ok {
				meta["knowledge_type"] = knowledgeType
			}
		}
		out[hash] = paragraphMetadata{content: rowString(row, "content"), meta: meta}
	}
	return out, nil
}

func coerceTopicMetadata(value any) map[string]any {
	switch typed := value.(type) {
	case map[string]any:
		return typed
	case string:
		if strings.TrimSpace(typed) == "" {
			return map[string]any{}
		}
		var decoded map[string]any
		if json.Unmarshal([]byte(typed), &decoded) != nil {
			return map[string]any{}
		}
		return decoded
	case []byte:
		return coerceTopicMetadata(string(typed))
	default:
		return map[string]any{}
	}
}
