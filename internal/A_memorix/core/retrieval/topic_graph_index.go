package retrieval

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"MaiGo/internal/A_memorix/core/utils"
)

type TopicImportanceSolver struct {
	config TopicGraphConfig
}

func NewTopicImportanceSolver(config *TopicGraphConfig) *TopicImportanceSolver {
	resolved := DefaultTopicGraphConfig()
	if config != nil {
		resolved = config.normalized()
	}
	return &TopicImportanceSolver{config: resolved}
}

func rowString(row map[string]any, key string) string {
	value, ok := row[key]
	if !ok || value == nil {
		return ""
	}
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	default:
		return fmt.Sprint(value)
	}
}

func rowFloat(row map[string]any, key string) float64 {
	value, ok := row[key]
	if !ok || value == nil {
		return 0
	}
	switch typed := value.(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int64:
		return float64(typed)
	case int:
		return float64(typed)
	case int32:
		return float64(typed)
	case []byte:
		var parsed float64
		_, _ = fmt.Sscan(string(typed), &parsed)
		return parsed
	case string:
		var parsed float64
		_, _ = fmt.Sscan(typed, &parsed)
		return parsed
	default:
		return 0
	}
}

func rowInt(row map[string]any, key string) int {
	return int(rowFloat(row, key))
}

func (s *TopicImportanceSolver) loadAliasMap(metadata TopicGraphMetadataStore, nodeNameToIdx map[string]int) map[string][]int {
	aliasMap := make(map[string][]int)
	if metadata == nil {
		return aliasMap
	}
	rows, err := metadata.Query(`
        SELECT LOWER(TRIM(a.alias)) AS alias_low, LOWER(TRIM(p.canonical_name)) AS canon_low
        FROM person_identity_aliases a
        JOIN person_identities p ON p.person_id = a.person_id
        WHERE a.alias IS NOT NULL AND TRIM(a.alias) != ''`)
	if err != nil {
		return aliasMap
	}
	for _, row := range rows {
		aliasLow := strings.ToLower(strings.TrimSpace(rowString(row, "alias_low")))
		canonLow := strings.ToLower(strings.TrimSpace(rowString(row, "canon_low")))
		index, ok := nodeNameToIdx[canonLow]
		if aliasLow == "" || !ok || len([]rune(aliasLow)) < 2 {
			continue
		}
		if _, stop := topicGenericStopEntities[aliasLow]; stop {
			continue
		}
		bucket := aliasMap[aliasLow]
		exists := false
		for _, value := range bucket {
			if value == index {
				exists = true
				break
			}
		}
		if !exists {
			aliasMap[aliasLow] = append(bucket, index)
		}
	}
	return aliasMap
}

func (s *TopicImportanceSolver) buildLiteralMatcher(nodeNames []string, nodeDF []float32, numParagraphs int, metadata TopicGraphMetadataStore, nodeNameToIdx map[string]int) (*topicAhoCorasick, map[string][]int) {
	buckets := make(map[string][]int)
	for i, name := range nodeNames {
		low := strings.ToLower(strings.TrimSpace(name))
		if isSpecificLiteralPattern(low, float64(nodeDF[i]), numParagraphs) {
			buckets[low] = append(buckets[low], i)
		}
	}
	for alias, indices := range s.loadAliasMap(metadata, nodeNameToIdx) {
		if !isSpecificLiteralPattern(alias, 1.0, numParagraphs) {
			continue
		}
		bucket := buckets[alias]
		for _, index := range indices {
			exists := false
			for _, value := range bucket {
				if value == index {
					exists = true
					break
				}
			}
			if !exists {
				bucket = append(bucket, index)
			}
		}
		buckets[alias] = bucket
	}
	matcher := newTopicAhoCorasick()
	patterns := make(map[string][]int, len(buckets))
	for pattern, indices := range buckets {
		matcher.addPattern(pattern)
		patterns[pattern] = indices
	}
	matcher.build()
	return matcher, patterns
}

func (s *TopicImportanceSolver) BuildIndex(paragraphVectorStore, graphVectorStore TopicGraphVectorStore, snapshot GraphSnapshot, metadata TopicGraphMetadataStore, cacheKey topicIndexKey, previousFullBuilds int) (*TopicImportanceIndex, error) {
	dimension := 0
	if paragraphVectorStore != nil {
		dimension = paragraphVectorStore.Dimension()
	}
	if graphVectorStore == nil {
		graphVectorStore = paragraphVectorStore
	}
	paraRows, err := metadata.Query(`
        SELECT hash, LOWER(content) AS content_low,
               COALESCE(event_time_end, event_time, updated_at, created_at, 0.0) AS eff_time
        FROM paragraphs
        WHERE (is_deleted IS NULL OR is_deleted = 0)
        ORDER BY hash ASC`)
	if err != nil {
		return nil, err
	}
	paragraphHashes := make([]string, 0, len(paraRows))
	paragraphContentLower := make([]string, 0, len(paraRows))
	timestamps := make([]float64, 0, len(paraRows))
	for _, row := range paraRows {
		hash := strings.TrimSpace(rowString(row, "hash"))
		if hash == "" {
			continue
		}
		paragraphHashes = append(paragraphHashes, hash)
		paragraphContentLower = append(paragraphContentLower, rowString(row, "content_low"))
		timestamps = append(timestamps, rowFloat(row, "eff_time"))
	}
	paraRows = nil
	numParagraphs := len(paragraphHashes)
	paragraphHashToIdx := make(map[string]int, numParagraphs)
	for i, hash := range paragraphHashes {
		paragraphHashToIdx[hash] = i
	}
	paragraphFreshness := computeTemporalFreshness(timestamps, s.config.TemporalFreshnessStrength)
	paragraphVectors, paragraphHasVector := fetchVectorsMatrix(paragraphVectorStore, paragraphHashes, dimension, "")

	nodeNames := append([]string(nil), snapshot.NodeNames...)
	numNodes := len(nodeNames)
	nodeNamesLower := make([]string, numNodes)
	nodeNameToIdx := make(map[string]int, numNodes)
	nodeHashes := make([]string, numNodes)
	nodeHashToIdx := make(map[string]int, numNodes)
	for i, name := range nodeNames {
		canon := strings.ToLower(strings.TrimSpace(name))
		nodeNamesLower[i] = canon
		nodeNameToIdx[canon] = i
		if name != canon {
			nodeNameToIdx[name] = i
		}
		hash, hashErr := utils.ComputeHash(canon)
		if hashErr != nil {
			return nil, hashErr
		}
		nodeHashes[i] = hash
		nodeHashToIdx[hash] = i
	}
	nodeVectors, nodeHasVector := fetchVectorsMatrix(graphVectorStore, nodeHashes, dimension, "entity:")

	nodeDF := make([]float32, numNodes)
	peP := make([]int, 0)
	peU := make([]int, 0)
	peWeights := make([]float64, 0)
	groundedParagraphs := make([]map[int]struct{}, numNodes)
	for i := range groundedParagraphs {
		groundedParagraphs[i] = map[int]struct{}{}
	}
	if numParagraphs > 0 && numNodes > 0 {
		peRows, queryErr := metadata.Query(`
            SELECT pe.paragraph_hash, pe.entity_hash, COALESCE(pe.mention_count, 1) AS mention_count
            FROM paragraph_entities pe
            JOIN paragraphs p ON p.hash = pe.paragraph_hash
            WHERE (p.is_deleted IS NULL OR p.is_deleted = 0)`)
		if queryErr != nil {
			return nil, queryErr
		}
		for _, row := range peRows {
			pIdx, ok := paragraphHashToIdx[rowString(row, "paragraph_hash")]
			if !ok {
				continue
			}
			uIdx, ok := nodeHashToIdx[rowString(row, "entity_hash")]
			if !ok {
				continue
			}
			mention := maxInt(1, rowInt(row, "mention_count"))
			grounded := false
			nameLow := nodeNamesLower[uIdx]
			if nameLow != "" && strings.Contains(paragraphContentLower[pIdx], nameLow) {
				grounded = true
			}
			factor := 0.55
			if grounded {
				factor = 1.0
				groundedParagraphs[uIdx][pIdx] = struct{}{}
			}
			nodeDF[uIdx] += 1
			peP = append(peP, pIdx)
			peU = append(peU, uIdx)
			peWeights = append(peWeights, math.Log(1.0+float64(mention))*factor)
		}
	}
	nodeIDF := make([]float32, numNodes)
	for i := range nodeIDF {
		nodeIDF[i] = float32(math.Log((float64(numParagraphs)+1.0)/(float64(nodeDF[i])+1.0)) + 1.0)
	}
	literalMatcher, patternToNodes := s.buildLiteralMatcher(nodeNames, nodeDF, numParagraphs, metadata, nodeNameToIdx)

	var rawPN *csrMatrix
	if len(peWeights) > 0 {
		entries := make([]csrEntry, 0, len(peWeights))
		for i := range peWeights {
			entries = append(entries, csrEntry{row: peP[i], col: peU[i], val: float32(peWeights[i] * float64(nodeIDF[peU[i]]))})
		}
		rawPN = buildCSR(numParagraphs, numNodes, entries)
	} else {
		rawPN = newCSRMatrix(numParagraphs, numNodes)
	}
	paragraphNodeMatrix := rawPN
	if rowSums := rawPN.sumRows(); len(rowSums) > 0 {
		inv := make([]float32, len(rowSums))
		for i, value := range rowSums {
			if value > 1e-8 {
				inv[i] = float32(1.0 / math.Sqrt(float64(value)))
			}
		}
		paragraphNodeMatrix = rawPN.scaleRows(inv)
	}

	relRows, err := metadata.Query(`
        SELECT hash, subject, predicate, object,
               COALESCE(confidence, 1.0) AS confidence,
               COALESCE(retention_strength, 1.0) AS retention_strength
        FROM relations
        WHERE (is_inactive IS NULL OR is_inactive = 0)
        ORDER BY hash ASC`)
	if err != nil {
		return nil, err
	}
	relationHashes := make([]string, 0, len(relRows))
	relationTriples := make([][3]string, 0, len(relRows))
	relationEndpoints := make([][2]int32, 0, len(relRows))
	relationWeights := make([]float32, 0, len(relRows))
	relHashToIdx := make(map[string]int, len(relRows))
	for _, row := range relRows {
		hash := strings.TrimSpace(rowString(row, "hash"))
		if hash == "" {
			continue
		}
		subject := strings.ToLower(strings.TrimSpace(rowString(row, "subject")))
		predicate := strings.ToLower(strings.TrimSpace(rowString(row, "predicate")))
		object := strings.ToLower(strings.TrimSpace(rowString(row, "object")))
		confidence := math.Max(0.05, rowFloat(row, "confidence"))
		retention := math.Max(0.20, math.Min(1.25, rowFloat(row, "retention_strength")))
		u, uOK := nodeNameToIdx[subject]
		v, vOK := nodeNameToIdx[object]
		if !uOK {
			u = -1
		}
		if !vOK {
			v = -1
		}
		relHashToIdx[hash] = len(relationHashes)
		relationHashes = append(relationHashes, hash)
		relationTriples = append(relationTriples, [3]string{subject, predicate, object})
		relationEndpoints = append(relationEndpoints, [2]int32{int32(u), int32(v)})
		relationWeights = append(relationWeights, float32(confidence*(0.75+0.25*retention)))
	}
	numRelations := len(relationHashes)
	relationVectors, relationHasVector := fetchVectorsMatrix(graphVectorStore, relationHashes, dimension, "relation:")

	prP := make([]int, 0)
	prR := make([]int, 0)
	prWeights := make([]float64, 0)
	paragraphRelationLists := make([][]relationGrounding, numParagraphs)
	if numParagraphs > 0 && numRelations > 0 {
		prRows, queryErr := metadata.Query(`
            SELECT pr.paragraph_hash, pr.relation_hash
            FROM paragraph_relations pr
            JOIN paragraphs p ON p.hash = pr.paragraph_hash
            WHERE (p.is_deleted IS NULL OR p.is_deleted = 0)`)
		if queryErr != nil {
			return nil, queryErr
		}
		for _, row := range prRows {
			pIdx, ok := paragraphHashToIdx[rowString(row, "paragraph_hash")]
			if !ok {
				continue
			}
			rIdx, ok := relHashToIdx[rowString(row, "relation_hash")]
			if !ok {
				continue
			}
			triple := relationTriples[rIdx]
			textLow := paragraphContentLower[pIdx]
			subjIn := triple[0] != "" && strings.Contains(textLow, triple[0])
			objIn := triple[2] != "" && strings.Contains(textLow, triple[2])
			predIn := triple[1] != "" && strings.Contains(textLow, triple[1])
			grounding := 0.25
			if subjIn && objIn {
				grounding = 1.0
			} else if subjIn || objIn {
				if predIn {
					grounding = 0.62
				} else {
					grounding = 0.50
				}
			}
			weight := grounding * float64(relationWeights[rIdx])
			prP = append(prP, pIdx)
			prR = append(prR, rIdx)
			prWeights = append(prWeights, weight)
			paragraphRelationLists[pIdx] = append(paragraphRelationLists[pIdx], relationGrounding{relation: rIdx, weight: float32(weight)})
		}
	}
	paragraphContentLower = nil
	nodeNamesLower = nil
	var paragraphRelationMatrix *csrMatrix
	if len(prWeights) > 0 {
		entries := make([]csrEntry, 0, len(prWeights))
		for i := range prWeights {
			entries = append(entries, csrEntry{row: prP[i], col: prR[i], val: float32(prWeights[i])})
		}
		paragraphRelationMatrix = buildCSR(numParagraphs, numRelations, entries)
	} else {
		paragraphRelationMatrix = newCSRMatrix(numParagraphs, numRelations)
	}

	sketchK := minInt(48, maxInt(16, s.config.ProbeSketchSize))
	validPIdx := indicesWhere(paragraphHasVector)
	pSampleLocal := deterministicSampleIndices(len(validPIdx), sketchK)
	pSample := make([]int, len(pSampleLocal))
	for i, sample := range pSampleLocal {
		pSample[i] = validPIdx[sample]
	}
	paraProbe := newDenseMatrix(0, dimension)
	if len(pSample) > 0 {
		paraProbe = newDenseMatrix(len(pSample), dimension)
		for i, sample := range pSample {
			copy(paraProbe.row(i), paragraphVectors.row(sample))
		}
	}
	validEIdx := indicesWhere(nodeHasVector)
	eTakeLocal := deterministicSampleIndices(len(validEIdx), sketchK)
	eTake := make([]int, len(eTakeLocal))
	for i, sample := range eTakeLocal {
		eTake[i] = validEIdx[sample]
	}
	entityProbe := newDenseMatrix(0, dimension)
	if len(eTake) > 0 {
		entityProbe = newDenseMatrix(len(eTake), dimension)
		for i, take := range eTake {
			copy(entityProbe.row(i), nodeVectors.row(take))
		}
	}
	validRIdx := indicesWhere(relationHasVector)
	rTakeLocal := deterministicSampleIndices(len(validRIdx), sketchK)
	rTake := make([]int, len(rTakeLocal))
	for i, sample := range rTakeLocal {
		rTake[i] = validRIdx[sample]
	}
	relationProbe := newDenseMatrix(0, dimension)
	if len(rTake) > 0 {
		relationProbe = newDenseMatrix(len(rTake), dimension)
		for i, take := range rTake {
			copy(relationProbe.row(i), relationVectors.row(take))
		}
	}

	queryLikeProbes := relationProbe
	if queryLikeProbes.rows < 4 {
		if paraProbe.rows >= 4 {
			queryLikeProbes = paraProbe
		} else {
			queryLikeProbes = entityProbe
		}
	}
	paragraphCSLSBias := computeCSLSItemBias(paragraphVectors, paragraphHasVector, queryLikeProbes)
	nodeCSLSBias := computeCSLSItemBias(nodeVectors, nodeHasVector, queryLikeProbes)
	relationCSLSBias := computeCSLSItemBias(relationVectors, relationHasVector, queryLikeProbes)

	paraProbeBias := make([]float32, len(pSample))
	for i, sample := range pSample {
		paraProbeBias[i] = paragraphCSLSBias[sample]
	}
	entityProbeBias := make([]float32, len(eTake))
	for i, take := range eTake {
		entityProbeBias[i] = nodeCSLSBias[take]
	}
	relationProbeBias := make([]float32, len(rTake))
	for i, take := range rTake {
		relationProbeBias[i] = relationCSLSBias[take]
	}

	eProbeInc := make([]map[int]struct{}, len(eTake))
	rProbeInc := make([]map[int]struct{}, len(rTake))
	pnCSC := paragraphNodeMatrix.toCSC()
	prCSC := paragraphRelationMatrix.toCSC()
	for i, probe := range eTake {
		inc := make(map[int]struct{})
		rows, _ := pnCSC.column(probe)
		for _, row := range rows {
			inc[int(row)] = struct{}{}
		}
		eProbeInc[i] = inc
	}
	for i, probe := range rTake {
		inc := make(map[int]struct{})
		rows, _ := prCSC.column(probe)
		for _, row := range rows {
			inc[int(row)] = struct{}{}
		}
		if probe < len(relationEndpoints) {
			u, v := relationEndpoints[probe][0], relationEndpoints[probe][1]
			if u >= 0 {
				rows, _ := pnCSC.column(int(u))
				for _, row := range rows {
					inc[int(row)] = struct{}{}
				}
			}
			if v >= 0 {
				rows, _ := pnCSC.column(int(v))
				for _, row := range rows {
					inc[int(row)] = struct{}{}
				}
			}
		}
		rProbeInc[i] = inc
	}
	rpMask := cooccurrenceMask(rProbeInc, pSample, len(pSample))
	reMask := cooccurrenceCross(rProbeInc, eProbeInc)
	eeMask := cooccurrenceSelf(eProbeInc)
	rrMask := cooccurrenceSelf(rProbeInc)
	coneBaseline, paraTail, entityTail, relationTail, queryConeShift, fallbackPara, fallbackEntity, fallbackRelation := calibrateFallbackNulls(
		paraProbe, paraProbeBias, entityProbe, entityProbeBias, relationProbe, relationProbeBias,
		rpMask, reMask, eeMask, rrMask, s.config.CSLSDebiasWeight, dimension)

	_, normPropagation, colStochastic, danglingMask := s.buildAugmentedGraph(snapshot.RawAdj, nodeNames, nodeVectors, nodeHasVector, nodeCSLSBias, groundedParagraphs, graphVectorStore, nodeHashes)
	// 若向量库支持只读流式加权累加，预先计算段落去锥偏移并允许原地平滑，
	// 避免同时在 Go 堆保留 paragraphVectors 与 smoothedParaVecs 两份 113 MiB 矩阵。
	accStore, canStreamParaAcc := paragraphVectorStore.(topicGraphDeconedAccStore)
	var precomputedPConeShift []float32
	if canStreamParaAcc {
		precomputedPConeShift = computeParagraphConeShift(paragraphVectors, paragraphHasVector, dimension)
	}
	contextualNodeVecs, smoothedParaVecs := s.computeGraphSmoothedRepresentations(paragraphVectors, paragraphHasVector, nodeVectors, nodeHasVector, rawPN, normPropagation, dimension, canStreamParaAcc)
	if canStreamParaAcc {
		paragraphVectors = nil
	}
	topicCentroids, softResponsibilities := s.discoverSoftTopics(smoothedParaVecs, paragraphHasVector)
	topicCount := topicCentroids.rows

	globalPR, nodeTopicImportance, paragraphTopicImportance, topicQueryCentroids, summaries, solveErr := s.solveTopicImportance(
		topicCentroids, softResponsibilities, paragraphHashes, paragraphVectors, accStore, precomputedPConeShift, paragraphHasVector,
		paragraphFreshness, smoothedParaVecs, nodeNames, nodeVectors, nodeHasVector, contextualNodeVecs,
		nodeIDF, relationEndpoints, relationWeights, relationVectors, relationHasVector,
		paragraphNodeMatrix, paragraphRelationMatrix, colStochastic, danglingMask, queryConeShift, dimension)
	if solveErr != nil {
		return nil, solveErr
	}

	return &TopicImportanceIndex{
		CacheKey: cacheKey, BuiltAt: float64(time.Now().UnixNano()) / 1e9, Dimension: dimension,
		FullBuildCount: previousFullBuilds + 1, BaseParagraphCount: maxInt(1, numParagraphs),
		ParagraphHashes: paragraphHashes, ParagraphHashToIdx: paragraphHashToIdx,
		ParagraphTimestamps: timestamps, ParagraphFreshness: paragraphFreshness,
		ParagraphCSLSBias: paragraphCSLSBias,
		NodeNames:         nodeNames, NodeHashes: nodeHashes, NodeNameToIdx: nodeNameToIdx, NodeHashToIdx: nodeHashToIdx,
		NodeDF: nodeDF, NodeIDF: nodeIDF, NodeCSLSBias: nodeCSLSBias,
		LiteralMatcher: literalMatcher, PatternToNodes: patternToNodes,
		RelationHashes: relationHashes, RelHashToIdx: relHashToIdx, RelationEndpoints: relationEndpoints,
		RelationWeights: relationWeights, RelationCSLSBias: relationCSLSBias,
		NormPropagation: normPropagation, ParagraphNodeMatrix: paragraphNodeMatrix,
		ParagraphRelationMatrix: paragraphRelationMatrix, ParagraphRelationLists: paragraphRelationLists,

		ConeBaseline: coneBaseline, ParaTailFactor: paraTail, EntityTailFactor: entityTail,
		RelationTailFactor: relationTail, QueryConeShift: queryConeShift,
		ParaProbeVectors: paraProbe, ParaProbeCSLSBias: paraProbeBias,
		EntityProbeVectors: entityProbe, EntityProbeCSLSBias: entityProbeBias,
		RelationProbeVectors: relationProbe, RelationProbeCSLSBias: relationProbeBias,
		FallbackParaNull: fallbackPara, FallbackEntityNull: fallbackEntity, FallbackRelationNull: fallbackRelation,
		TopicCount: topicCount, TopicSmoothedCentroids: topicCentroids, TopicQueryCentroids: topicQueryCentroids,
		GlobalNodePageRank: globalPR, NodeTopicImportance: nodeTopicImportance,
		ParagraphTopicImportance: paragraphTopicImportance, TopicSummaries: summaries,
	}, nil
}

func indicesWhere(mask []bool) []int {
	out := make([]int, 0, len(mask))
	for i, value := range mask {
		if value {
			out = append(out, i)
		}
	}
	return out
}

func cooccurrenceMask(inc []map[int]struct{}, columns []int, colCount int) [][]bool {
	mask := make([][]bool, len(inc))
	for i := range mask {
		mask[i] = make([]bool, colCount)
		for j, column := range columns {
			if _, ok := inc[i][column]; ok {
				mask[i][j] = true
			}
		}
	}
	return mask
}

func cooccurrenceCross(left, right []map[int]struct{}) [][]bool {
	mask := make([][]bool, len(left))
	for i := range left {
		mask[i] = make([]bool, len(right))
		for j := range right {
			overlap := false
			for value := range left[i] {
				if _, ok := right[j][value]; ok {
					overlap = true
					break
				}
			}
			mask[i][j] = overlap
		}
	}
	return mask
}

func cooccurrenceSelf(inc []map[int]struct{}) [][]bool {
	mask := cooccurrenceCross(inc, inc)
	for i := range mask {
		if i < len(mask) {
			mask[i][i] = true
		}
	}
	return mask
}

func calibrateFallbackNulls(paraProbe *denseMatrix, paraBias []float32, entityProbe *denseMatrix, entityBias []float32, relationProbe *denseMatrix, relationBias []float32, rpMask, reMask, eeMask, rrMask [][]bool, cslsWeight float64, dimension int) (float64, float64, float64, float64, []float32, [2]float64, [2]float64, [2]float64) {
	cone := 0.0
	if paraProbe.rows >= 4 {
		mean := meanRow(paraProbe, 0, paraProbe.rows)
		cone = math.Max(0, math.Min(0.88, dotProduct(mean, mean)))
	}
	queryRef := entityProbe
	if queryRef.rows < 4 {
		if relationProbe.rows >= 4 {
			queryRef = relationProbe
		} else {
			queryRef = paraProbe
		}
	}
	queryShift := make([]float32, dimension)
	if queryRef.rows >= 4 {
		mean := meanRow(queryRef, 0, queryRef.rows)
		coneSq := dotProduct(mean, mean)
		if coneSq > 0.14 {
			for i := range queryShift {
				queryShift[i] = float32(0.88 * float64(mean[i]))
			}
		}
	}
	cw := cslsWeight
	pMu, pStd, pTail := 0.0, 0.08, 1.0
	if relationProbe.rows >= 4 && paraProbe.rows >= 4 {
		values := similarityValues(relationProbe, paraProbe, paraBias, cw, rpMask, false)
		pMu, pStd, pTail = estimateTailSkewnessFactor(values)
	} else if paraProbe.rows >= 4 {
		values := similarityValues(paraProbe, paraProbe, paraBias, cw, nil, true)
		pMu, pStd, pTail = estimateTailSkewnessFactor(values)
	}
	eMu, eStd, eTail := pMu, pStd, pTail
	if relationProbe.rows >= 4 && entityProbe.rows >= 4 {
		values := similarityValues(relationProbe, entityProbe, entityBias, cw, reMask, false)
		eMu, eStd, eTail = estimateTailSkewnessFactor(values)
	} else if entityProbe.rows >= 4 {
		values := similarityValues(entityProbe, entityProbe, entityBias, cw, eeMask, true)
		eMu, eStd, eTail = estimateTailSkewnessFactor(values)
	}
	rMu, rStd, rTail := eMu, eStd, eTail
	if relationProbe.rows >= 4 {
		values := similarityValues(relationProbe, relationProbe, relationBias, cw, rrMask, true)
		rMu, rStd, rTail = estimateTailSkewnessFactor(values)
	}
	return cone, pTail, eTail, rTail, queryShift, [2]float64{pMu, pStd}, [2]float64{eMu, eStd}, [2]float64{rMu, rStd}
}

func similarityValues(left, right *denseMatrix, rightBias []float32, cslsWeight float64, mask [][]bool, diagonal bool) []float64 {
	values := make([]float64, 0, left.rows*right.rows)
	for i := 0; i < left.rows; i++ {
		for j := 0; j < right.rows; j++ {
			if diagonal && i == j {
				continue
			}
			if mask != nil && i < len(mask) && j < len(mask[i]) && mask[i][j] {
				continue
			}
			value := dotProduct(left.row(i), right.row(j))
			if len(rightBias) == right.rows && cslsWeight > 0 {
				value -= cslsWeight * float64(rightBias[j])
			}
			values = append(values, value)
		}
	}
	return values
}

func meanRow(matrix *denseMatrix, start, end int) []float32 {
	out := make([]float32, matrix.cols)
	if end <= start || matrix.cols == 0 {
		return out
	}
	for i := start; i < end; i++ {
		row := matrix.row(i)
		for j, value := range row {
			out[j] += value
		}
	}
	count := float32(end - start)
	for j := range out {
		out[j] /= count
	}
	return out
}

func sortIndicesDescending(scores []float32) []int {
	indices := make([]int, len(scores))
	for i := range indices {
		indices[i] = i
	}
	sort.SliceStable(indices, func(i, j int) bool { return scores[indices[i]] > scores[indices[j]] })
	return indices
}
