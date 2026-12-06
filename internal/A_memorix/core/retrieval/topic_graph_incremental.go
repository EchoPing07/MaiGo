package retrieval

import (
	"math"
	"strings"
	"time"

	"MaiGo/internal/A_memorix/core/utils"
)

func (s *TopicImportanceSolver) ProjectIncremental(existing *TopicImportanceIndex, paragraphVectorStore, graphVectorStore TopicGraphVectorStore, snapshot GraphSnapshot, metadata TopicGraphMetadataStore, cacheKey topicIndexKey) (*TopicImportanceIndex, error) {
	if existing == nil || existing.TopicCount == 0 {
		return nil, nil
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
	currentHashes := make([]string, 0, len(paraRows))
	for _, row := range paraRows {
		hash := strings.TrimSpace(rowString(row, "hash"))
		if hash != "" {
			currentHashes = append(currentHashes, hash)
		}
	}
	currentSet := make(map[string]struct{}, len(currentHashes))
	for _, hash := range currentHashes {
		currentSet[hash] = struct{}{}
	}
	oldSet := make(map[string]struct{}, len(existing.ParagraphHashes))
	for _, hash := range existing.ParagraphHashes {
		oldSet[hash] = struct{}{}
		if _, ok := currentSet[hash]; !ok {
			return nil, nil
		}
	}
	addedHashes := make([]string, 0)
	for _, hash := range currentHashes {
		if _, ok := existing.ParagraphHashToIdx[hash]; !ok {
			addedHashes = append(addedHashes, hash)
		}
	}
	totalDrift := len(currentHashes) - existing.BaseParagraphCount
	maxAllowedDrift := maxInt(6, int(math.Round(float64(existing.BaseParagraphCount)*s.config.IncrementalDriftRatio)))
	if totalDrift > maxAllowedDrift {
		return nil, nil
	}
	nodeNames := append([]string(nil), snapshot.NodeNames...)
	if len(nodeNames) < len(existing.NodeNames) {
		return nil, nil
	}
	for i, name := range existing.NodeNames {
		if nodeNames[i] != name {
			return nil, nil
		}
	}
	dimension := existing.Dimension
	topicCount := existing.TopicCount
	contentByHash := make(map[string]string, len(paraRows))
	timeByHash := make(map[string]float64, len(paraRows))
	for _, row := range paraRows {
		hash := strings.TrimSpace(rowString(row, "hash"))
		contentByHash[hash] = rowString(row, "content_low")
		timeByHash[hash] = rowFloat(row, "eff_time")
	}
	paraRows = nil
	newParagraphHashes := append(append([]string(nil), existing.ParagraphHashes...), addedHashes...)
	numParagraphs := len(newParagraphHashes)
	paragraphHashToIdx := make(map[string]int, numParagraphs)
	timestamps := make([]float64, numParagraphs)
	for i, hash := range newParagraphHashes {
		paragraphHashToIdx[hash] = i
		timestamps[i] = timeByHash[hash]
	}
	paragraphFreshness := computeTemporalFreshness(timestamps, s.config.TemporalFreshnessStrength)
	oldNodeCount := len(existing.NodeNames)
	numNodes := len(nodeNames)
	nodeNameToIdx := make(map[string]int, numNodes)
	nodeHashes := make([]string, numNodes)
	nodeHashToIdx := make(map[string]int, numNodes)
	copy(nodeHashes, existing.NodeHashes)
	for i, name := range nodeNames {
		canon := strings.ToLower(strings.TrimSpace(name))
		nodeNameToIdx[canon] = i
		if name != canon {
			nodeNameToIdx[name] = i
		}
		if i >= oldNodeCount {
			hash, hashErr := utils.ComputeHash(canon)
			if hashErr != nil {
				return nil, hashErr
			}
			nodeHashes[i] = hash
		}
		nodeHashToIdx[nodeHashes[i]] = i
	}

	nodeNamesLower := make([]string, numNodes)
	for i, name := range nodeNames {
		nodeNamesLower[i] = strings.ToLower(name)
	}
	nodeDF := make([]float32, numNodes)
	peP := make([]int, 0)
	peU := make([]int, 0)
	peWeights := make([]float64, 0)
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
			pHash := rowString(row, "paragraph_hash")
			pIdx, ok := paragraphHashToIdx[pHash]
			if !ok {
				continue
			}
			uIdx, ok := nodeHashToIdx[rowString(row, "entity_hash")]
			if !ok {
				continue
			}
			mention := maxInt(1, rowInt(row, "mention_count"))
			grounded := strings.Contains(contentByHash[pHash], nodeNamesLower[uIdx])
			factor := 0.55
			if grounded {
				factor = 1.0
			}
			nodeDF[uIdx]++
			peP = append(peP, pIdx)
			peU = append(peU, uIdx)
			peWeights = append(peWeights, math.Log(1+float64(mention))*factor)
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
				inv[i] = float32(1 / math.Sqrt(float64(value)))
			}
		}
		paragraphNodeMatrix = rawPN.scaleRows(inv)
	}

	symmetricEntries := make([]csrEntry, 0)
	if snapshot.RawAdj != nil {
		for i := 0; i < snapshot.RawAdj.rows; i++ {
			for k := snapshot.RawAdj.indptr[i]; k < snapshot.RawAdj.indptr[i+1]; k++ {
				col := int(snapshot.RawAdj.indices[k])
				weight := snapshot.RawAdj.data[k] * 0.5
				symmetricEntries = append(symmetricEntries, csrEntry{row: i, col: col, val: weight}, csrEntry{row: col, col: i, val: weight})
			}
		}
	}
	symmetric := buildCSR(numNodes, numNodes, symmetricEntries)
	degrees := symmetric.sumRows()
	invSqrt := make([]float32, numNodes)
	for i, degree := range degrees {
		if degree > 1e-8 {
			invSqrt[i] = float32(1 / math.Sqrt(float64(degree)))
		}
	}
	normPropagation := symmetric.scaleRows(invSqrt).scaleCols(invSqrt)

	nodeTopicImportance := newDenseMatrix(numNodes, topicCount)
	nodeCSLSBias := make([]float32, numNodes)
	globalPR := make([]float32, numNodes)
	for i := 0; i < numNodes; i++ {
		globalPR[i] = float32(1.0 / float64(maxInt(1, numNodes)))
	}
	if oldNodeCount > 0 {
		for i := 0; i < oldNodeCount; i++ {
			for j := 0; j < topicCount; j++ {
				nodeTopicImportance.set(i, j, existing.NodeTopicImportance.at(i, j))
			}
			nodeCSLSBias[i] = existing.NodeCSLSBias[i]
			globalPR[i] = existing.GlobalNodePageRank[i]
		}
	}
	if len(nodeNames) > oldNodeCount {
		addedHashesNodes := nodeHashes[oldNodeCount:]
		addedVectors, addedValid := fetchVectorsMatrix(graphVectorStore, addedHashesNodes, dimension, "entity:")
		refG := existing.RelationProbeVectors
		if refG.rows < 4 {
			refG = existing.ParaProbeVectors
		}
		if refG.rows < 4 {
			refG = existing.EntityProbeVectors
		}
		if refG.rows >= 4 && anyTrue(addedValid) {
			for i := 0; i < addedVectors.rows; i++ {
				if !addedValid[i] {
					continue
				}
				values := make([]float64, refG.rows)
				for j := 0; j < refG.rows; j++ {
					values[j] = dotProduct(addedVectors.row(i), refG.row(j))
				}
				bg := quantile(values, 0.45)
				nodeCSLSBias[oldNodeCount+i] = float32(math.Max(-0.10, math.Min(0.14, bg-existing.FallbackEntityNull[0])))
			}
		}
		shifted := addedVectors.clone()
		for i := 0; i < shifted.rows; i++ {
			row := shifted.row(i)
			for j := range row {
				row[j] -= existing.QueryConeShift[j]
			}
		}
		l2NormalizeRows(shifted)
		affinity := shifted.multiply(existing.TopicQueryCentroids.transpose())
		semantic := newDenseMatrix(affinity.rows, topicCount)
		for i := 0; i < affinity.rows; i++ {
			if topicCount > 1 {
				values := make([]float64, topicCount)
				for j := 0; j < topicCount; j++ {
					values[j] = float64(affinity.at(i, j))
				}
				base := math.Max(0, math.Min(0.88, median(values)))
				for j, value := range values {
					semantic.set(i, j, float32(math.Max(0, (value-base)/math.Max(0.12, 1-base))))
				}
			} else {
				semantic.set(i, 0, float32(math.Max(0, float64(affinity.at(i, 0)))))
			}
			if !addedValid[i] {
				for j := 0; j < topicCount; j++ {
					semantic.set(i, j, 0)
				}
			}
		}
		neighborImportance := newDenseMatrix(affinity.rows, topicCount)
		if oldNodeCount > 0 {
			for row := 0; row < affinity.rows; row++ {
				globalRow := oldNodeCount + row
				for k := normPropagation.indptr[globalRow]; k < normPropagation.indptr[globalRow+1]; k++ {
					col := int(normPropagation.indices[k])
					if col >= oldNodeCount {
						continue
					}
					weight := normPropagation.data[k]
					for j := 0; j < topicCount; j++ {
						neighborImportance.set(row, j, neighborImportance.at(row, j)+weight*existing.NodeTopicImportance.at(col, j))
					}
				}
			}
		}
		for i := 0; i < affinity.rows; i++ {
			maximum := float32(0)
			for j := 0; j < topicCount; j++ {
				value := 0.55*neighborImportance.at(i, j) + 0.45*semantic.at(i, j)
				nodeTopicImportance.set(oldNodeCount+i, j, value)
				if value > maximum {
					maximum = value
				}
			}
			if maximum <= 1e-8 {
				for j := 0; j < topicCount; j++ {
					nodeTopicImportance.set(oldNodeCount+i, j, 0)
				}
			} else {
				for j := 0; j < topicCount; j++ {
					nodeTopicImportance.set(oldNodeCount+i, j, float32(math.Max(0, math.Min(1, float64(nodeTopicImportance.at(oldNodeCount+i, j))))))
				}
			}
		}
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
			pHash := rowString(row, "paragraph_hash")
			pIdx, ok := paragraphHashToIdx[pHash]
			if !ok {
				continue
			}
			rIdx, ok := relHashToIdx[rowString(row, "relation_hash")]
			if !ok {
				continue
			}
			triple := relationTriples[rIdx]
			textLow := contentByHash[pHash]
			subjectIn := triple[0] != "" && strings.Contains(textLow, triple[0])
			objectIn := triple[2] != "" && strings.Contains(textLow, triple[2])
			predicateIn := triple[1] != "" && strings.Contains(textLow, triple[1])
			grounding := 0.25
			if subjectIn && objectIn {
				grounding = 1.0
			} else if subjectIn || objectIn {
				if predicateIn {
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
	relationCSLSBias := make([]float32, numRelations)
	for i, hash := range relationHashes {
		if oldIndex, ok := existing.RelHashToIdx[hash]; ok {
			relationCSLSBias[i] = existing.RelationCSLSBias[oldIndex]
		}
	}

	oldParagraphCount := len(existing.ParagraphHashes)
	paragraphTopicImportance := newDenseMatrix(numParagraphs, topicCount)
	paragraphCSLSBias := make([]float32, numParagraphs)
	if oldParagraphCount > 0 {
		for i := 0; i < oldParagraphCount; i++ {
			paragraphCSLSBias[i] = existing.ParagraphCSLSBias[i]
			ratio := float64(paragraphFreshness[i]) / math.Max(1e-6, float64(existing.ParagraphFreshness[i]))
			for j := 0; j < topicCount; j++ {
				paragraphTopicImportance.set(i, j, float32(math.Max(0, math.Min(1, float64(existing.ParagraphTopicImportance.at(i, j))*ratio))))
			}
		}
	}
	if len(addedHashes) > 0 {
		addedVectors, addedValid := fetchVectorsMatrix(paragraphVectorStore, addedHashes, dimension, "")
		refP := existing.RelationProbeVectors
		if refP.rows < 4 {
			refP = existing.ParaProbeVectors
		}
		if refP.rows < 4 {
			refP = existing.EntityProbeVectors
		}
		if refP.rows >= 4 && anyTrue(addedValid) {
			for i := 0; i < addedVectors.rows; i++ {
				if !addedValid[i] {
					continue
				}
				values := make([]float64, refP.rows)
				for j := 0; j < refP.rows; j++ {
					values[j] = dotProduct(addedVectors.row(i), refP.row(j))
				}
				bg := quantile(values, 0.45)
				paragraphCSLSBias[oldParagraphCount+i] = float32(math.Max(-0.10, math.Min(0.14, bg-existing.FallbackParaNull[0])))
			}
		}
		rawSemantic := addedVectors.multiply(existing.TopicSmoothedCentroids.transpose())
		semantic := newDenseMatrix(rawSemantic.rows, topicCount)
		for i := 0; i < rawSemantic.rows; i++ {
			if topicCount > 1 {
				values := make([]float64, topicCount)
				for j := 0; j < topicCount; j++ {
					values[j] = float64(rawSemantic.at(i, j))
				}
				base := math.Max(0, math.Min(0.88, median(values)))
				for j, value := range values {
					semantic.set(i, j, float32(math.Max(0, (value-base)/math.Max(0.12, 1-base))))
				}
			} else {
				semantic.set(i, 0, float32(math.Max(0, float64(rawSemantic.at(i, 0)))))
			}
			if !addedValid[i] {
				for j := 0; j < topicCount; j++ {
					semantic.set(i, j, 0)
				}
			}
		}
		graph := newDenseMatrix(len(addedHashes), topicCount)
		for row := 0; row < len(addedHashes); row++ {
			globalRow := oldParagraphCount + row
			for k := paragraphNodeMatrix.indptr[globalRow]; k < paragraphNodeMatrix.indptr[globalRow+1]; k++ {
				col := int(paragraphNodeMatrix.indices[k])
				weight := paragraphNodeMatrix.data[k]
				for j := 0; j < topicCount; j++ {
					graph.set(row, j, graph.at(row, j)+weight*nodeTopicImportance.at(col, j))
				}
			}
		}
		normalizeRows := func(matrix *denseMatrix) *denseMatrix {
			out := newDenseMatrix(matrix.rows, matrix.cols)
			for i := 0; i < matrix.rows; i++ {
				maximum := float32(0)
				for j := 0; j < matrix.cols; j++ {
					if matrix.at(i, j) > maximum {
						maximum = matrix.at(i, j)
					}
				}
				if maximum > 1e-8 {
					for j := 0; j < matrix.cols; j++ {
						out.set(i, j, matrix.at(i, j)/maximum)
					}
				}
			}
			return out
		}
		graphNorm := normalizeRows(graph)
		semNorm := normalizeRows(semantic)
		ratio := float32(s.config.ParagraphGraphImportanceRatio)
		for i := 0; i < len(addedHashes); i++ {
			fresh := paragraphFreshness[oldParagraphCount+i]
			for j := 0; j < topicCount; j++ {
				value := (ratio*graphNorm.at(i, j) + (1-ratio)*semNorm.at(i, j)) * fresh
				paragraphTopicImportance.set(oldParagraphCount+i, j, float32(math.Max(0, math.Min(1, float64(value)))))
			}
		}
	}

	return &TopicImportanceIndex{
		CacheKey: cacheKey, BuiltAt: float64(time.Now().UnixNano()) / 1e9, Dimension: dimension,
		FullBuildCount: existing.FullBuildCount, IncrementalUpdateCount: existing.IncrementalUpdateCount + 1,
		BaseParagraphCount: existing.BaseParagraphCount,
		ParagraphHashes:    newParagraphHashes, ParagraphHashToIdx: paragraphHashToIdx,
		ParagraphTimestamps: timestamps, ParagraphFreshness: paragraphFreshness,
		ParagraphCSLSBias: paragraphCSLSBias,
		NodeNames:         nodeNames, NodeHashes: nodeHashes, NodeNameToIdx: nodeNameToIdx, NodeHashToIdx: nodeHashToIdx,
		NodeDF: nodeDF, NodeIDF: nodeIDF, NodeCSLSBias: nodeCSLSBias,
		LiteralMatcher: literalMatcher, PatternToNodes: patternToNodes,
		RelationHashes: relationHashes, RelHashToIdx: relHashToIdx, RelationEndpoints: relationEndpoints,
		RelationWeights: relationWeights, RelationCSLSBias: relationCSLSBias,
		NormPropagation: normPropagation, ParagraphNodeMatrix: paragraphNodeMatrix,
		ParagraphRelationMatrix: paragraphRelationMatrix, ParagraphRelationLists: paragraphRelationLists,
		ConeBaseline: existing.ConeBaseline, ParaTailFactor: existing.ParaTailFactor,
		EntityTailFactor: existing.EntityTailFactor, RelationTailFactor: existing.RelationTailFactor,
		QueryConeShift:   existing.QueryConeShift,
		ParaProbeVectors: existing.ParaProbeVectors, ParaProbeCSLSBias: existing.ParaProbeCSLSBias,
		EntityProbeVectors: existing.EntityProbeVectors, EntityProbeCSLSBias: existing.EntityProbeCSLSBias,
		RelationProbeVectors: existing.RelationProbeVectors, RelationProbeCSLSBias: existing.RelationProbeCSLSBias,
		FallbackParaNull: existing.FallbackParaNull, FallbackEntityNull: existing.FallbackEntityNull,
		FallbackRelationNull: existing.FallbackRelationNull,
		TopicCount:           topicCount, TopicSmoothedCentroids: existing.TopicSmoothedCentroids,
		TopicQueryCentroids: existing.TopicQueryCentroids,
		GlobalNodePageRank:  globalPR, NodeTopicImportance: nodeTopicImportance,
		ParagraphTopicImportance: paragraphTopicImportance, TopicSummaries: existing.TopicSummaries,
	}, nil
}
