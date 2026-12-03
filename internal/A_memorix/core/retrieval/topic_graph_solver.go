package retrieval

import (
	"math"
	"strings"
)

func (s *TopicImportanceSolver) buildAugmentedGraph(rawAdj *csrMatrix, nodeNames []string, nodeVectors *denseMatrix, nodeHasVector []bool, nodeCSLSBias []float32, groundedParagraphs []map[int]struct{}, nodeSearchStore TopicGraphVectorStore, nodeHashes []string) (*csrMatrix, *csrMatrix, *csrMatrix, []bool) {
	numNodes := len(nodeNames)
	if numNodes == 0 {
		empty := newCSRMatrix(0, 0)
		return empty, empty, empty, []bool{}
	}
	if rawAdj == nil {
		rawAdj = newCSRMatrix(numNodes, numNodes)
	}
	symmetric := make([]csrEntry, 0, rawAdj.nnz()*2)
	for i := 0; i < rawAdj.rows; i++ {
		for k := rawAdj.indptr[i]; k < rawAdj.indptr[i+1]; k++ {
			col := int(rawAdj.indices[k])
			weight := rawAdj.data[k] * 0.5
			symmetric = append(symmetric, csrEntry{row: i, col: col, val: weight}, csrEntry{row: col, col: i, val: weight})
		}
	}
	sym := buildCSR(numNodes, numNodes, symmetric)
	entries := make([]csrEntry, 0, sym.nnz())
	structPairs := make(map[[2]int]struct{})
	for i := 0; i < sym.rows; i++ {
		for k := sym.indptr[i]; k < sym.indptr[i+1]; k++ {
			col := int(sym.indices[k])
			weight := sym.data[k]
			if i == col || weight <= 0 {
				continue
			}
			structPairs[[2]int{i, col}] = struct{}{}
			shared := intersects(groundedParagraphs[i], groundedParagraphs[col])
			either := len(groundedParagraphs[i]) > 0 || len(groundedParagraphs[col]) > 0
			reliability := 0.30
			if shared {
				reliability = 1.0
			} else if either {
				reliability = 0.55
			}
			entries = append(entries, csrEntry{row: i, col: col, val: weight * float32(reliability)})
		}
	}
	if s.config.EnableSynonymEdges {
		valid := indicesWhere(nodeHasVector)
		if len(valid) >= 3 {
			validVectors := newDenseMatrix(len(valid), nodeVectors.cols)
			localBias := make([]float32, len(valid))
			for i, index := range valid {
				copy(validVectors.row(i), nodeVectors.row(index))
				localBias[i] = nodeCSLSBias[index]
			}
			cslsW := s.config.CSLSDebiasWeight
			sampleLocal := deterministicSampleIndices(len(valid), 64)
			var eMu, eStd, eTail float64
			if len(sampleLocal) >= 4 {
				sampleVectors := newDenseMatrix(len(sampleLocal), validVectors.cols)
				sampleBias := make([]float32, len(sampleLocal))
				sampleNode := make([]int, len(sampleLocal))
				for i, local := range sampleLocal {
					copy(sampleVectors.row(i), validVectors.row(local))
					sampleBias[i] = localBias[local]
					sampleNode[i] = valid[local]
				}
				ee := make([]float64, len(sampleLocal)*len(sampleLocal))
				mask := make([][]bool, len(sampleLocal))
				for i := range mask {
					mask[i] = make([]bool, len(sampleLocal))
					mask[i][i] = true
				}
				for i := range mask {
					for j := i + 1; j < len(sampleLocal); j++ {
						ui, uj := sampleNode[i], sampleNode[j]
						_, structural := structPairs[[2]int{ui, uj}]
						_, reverse := structPairs[[2]int{uj, ui}]
						if structural || reverse || intersects(groundedParagraphs[ui], groundedParagraphs[uj]) {
							mask[i][j] = true
							mask[j][i] = true
						}
					}
				}
				for i := 0; i < len(sampleLocal); i++ {
					for j := 0; j < len(sampleLocal); j++ {
						ee[i*len(sampleLocal)+j] = dotProduct(sampleVectors.row(i), sampleVectors.row(j)) -
							0.50*cslsW*float64(sampleBias[i]+sampleBias[j])
					}
				}
				values := make([]float64, 0)
				for i := 0; i < len(sampleLocal); i++ {
					for j := 0; j < len(sampleLocal); j++ {
						if !mask[i][j] {
							values = append(values, ee[i*len(sampleLocal)+j])
						}
					}
				}
				if len(values) < 8 {
					values = values[:0]
					for i := 0; i < len(sampleLocal); i++ {
						for j := 0; j < len(sampleLocal); j++ {
							if i != j {
								values = append(values, ee[i*len(sampleLocal)+j])
							}
						}
					}
				}
				eMu, eStd, eTail = estimateTailSkewnessFactor(values)
			} else {
				eMu, eStd, eTail = 0, 0.08, 1
			}
			baseMu := math.Max(0, eMu)
			coneDenom := math.Max(0.14, 1.0-baseMu)
			adaptiveFloor := math.Min(s.config.SynonymSimilarityThreshold, math.Max(0.30, (2.85*eTail*eStd)/coneDenom))
			zSynFloor := math.Max(2.65*eTail, 1.02*evtNoiseCeiling(len(valid), 0.92, 1, 48, 0.032))
			topK := minInt(s.config.SynonymTopK+1, len(valid))
			synWeight := s.config.SynonymEdgeWeight

			neighbors, sims := searchNodeNeighbors(nodeSearchStore, nodeHashes, nodeVectors, valid, topK)
			nbrSets := make([]map[int]struct{}, len(valid))
			for i := range nbrSets {
				set := make(map[int]struct{}, len(neighbors[i]))
				for _, neighbor := range neighbors[i] {
					if neighbor != i {
						set[neighbor] = struct{}{}
					}
				}
				nbrSets[i] = set
			}
			for i := 0; i < len(valid); i++ {
				u := valid[i]
				for position, j := range neighbors[i] {
					if j <= i || j < 0 || j >= len(valid) {
						continue
					}
					if _, mutual := nbrSets[j][i]; !mutual {
						continue
					}
					v := valid[j]
					if _, exists := structPairs[[2]int{u, v}]; exists {
						continue
					}
					if hasConflictingSlotTokens(nodeNames[u], nodeNames[v]) {
						continue
					}
					cslsSim := sims[i][position] - 0.50*cslsW*float64(localBias[i]+localBias[j])
					zSyn := (cslsSim - eMu) / eStd
					adjSim := (cslsSim - baseMu) / coneDenom
					if zSyn < zSynFloor || adjSim < adaptiveFloor {
						continue
					}
					weight := math.Min(1.0, adjSim) * synWeight
					entries = append(entries, csrEntry{row: u, col: v, val: float32(weight)}, csrEntry{row: v, col: u, val: float32(weight)})
				}
			}
		}
	}
	augmented := buildCSR(numNodes, numNodes, entries)
	degrees := augmented.sumRows()
	dangling := make([]bool, numNodes)
	invSqrt := make([]float32, numNodes)
	invDeg := make([]float32, numNodes)
	for i, degree := range degrees {
		if degree <= 1e-8 {
			dangling[i] = true
			continue
		}
		invSqrt[i] = float32(1.0 / math.Sqrt(float64(degree)))
		invDeg[i] = float32(1.0 / float64(degree))
	}
	normPropagation := augmented.scaleRows(invSqrt).scaleCols(invSqrt)
	colStochastic := augmented.scaleCols(invDeg)
	return augmented, normPropagation, colStochastic, dangling
}

func intersects(left, right map[int]struct{}) bool {
	if len(left) == 0 || len(right) == 0 {
		return false
	}
	if len(left) > len(right) {
		left, right = right, left
	}
	for value := range left {
		if _, ok := right[value]; ok {
			return true
		}
	}
	return false
}

func searchNodeNeighbors(store TopicGraphVectorStore, nodeHashes []string, nodeVectors *denseMatrix, valid []int, topK int) ([][]int, [][]float64) {
	neighbors := make([][]int, len(valid))
	sims := make([][]float64, len(valid))
	if store == nil || topK < 1 {
		for i := range valid {
			neighbors[i] = []int{i}
			sims[i] = []float64{1}
		}
		return neighbors, sims
	}
	position := make(map[string]int, len(valid))
	for local, index := range valid {
		if index < len(nodeHashes) {
			position[nodeHashes[index]] = local
		}
	}
	for local, index := range valid {
		ids, scores, err := store.Search(nodeVectors.row(index), topK, false, nil)
		if err != nil {
			continue
		}
		for i, id := range ids {
			raw := strings.TrimPrefix(id, "entity:")
			mapped, ok := position[raw]
			if !ok {
				continue
			}
			neighbors[local] = append(neighbors[local], mapped)
			score := 0.0
			if i < len(scores) {
				score = scores[i]
			}
			sims[local] = append(sims[local], score)
		}
	}
	return neighbors, sims
}

func (s *TopicImportanceSolver) computeGraphSmoothedRepresentations(paragraphVectors *denseMatrix, paragraphHasVector []bool, nodeVectors *denseMatrix, nodeHasVector []bool, rawPN *csrMatrix, normPropagation *csrMatrix, dimension int) (*denseMatrix, *denseMatrix) {
	numNodes := nodeVectors.rows
	numParagraphs := paragraphVectors.rows
	if numNodes == 0 {
		return newDenseMatrix(0, dimension), paragraphVectors.clone()
	}
	pValid := 0
	for _, value := range paragraphHasVector {
		if value {
			pValid++
		}
	}
	nValid := 0
	for _, value := range nodeHasVector {
		if value {
			nValid++
		}
	}
	hasPCone := pValid >= 4
	hasNCone := nValid >= 4
	meanP := make([]float32, dimension)
	if hasPCone {
		meanP = meanMasked(paragraphVectors, paragraphHasVector)
	}
	meanN := make([]float32, dimension)
	if hasNCone {
		meanN = meanMasked(nodeVectors, nodeHasVector)
	}
	var pToNShift []float32
	if hasPCone && hasNCone {
		diff := make([]float32, dimension)
		for i := range diff {
			diff[i] = meanP[i] - meanN[i]
		}
		if vectorNorm(diff) > 0.16 {
			pToNShift = make([]float32, dimension)
			for i := range pToNShift {
				pToNShift[i] = 0.85 * diff[i]
			}
		}
	}
	var nodeFromPara *denseMatrix
	hasParaCtx := make([]bool, numNodes)
	if numParagraphs > 0 && rawPN.nnz() > 0 {
		colSums := rawPN.sumCols()
		invCol := make([]float32, len(colSums))
		for i, value := range colSums {
			if value > 1e-8 {
				invCol[i] = float32(1.0 / float64(value))
			}
		}
		aligned := paragraphVectors
		if pToNShift != nil {
			aligned = paragraphVectors.clone()
			for i := 0; i < aligned.rows; i++ {
				row := aligned.row(i)
				for j := range row {
					row[j] -= pToNShift[j]
				}
			}
		}
		nodeFromPara = rawPN.transpose().scaleRows(invCol).mulDense(aligned)
		_, hasParaCtx = l2NormalizeRows(nodeFromPara)
	} else {
		nodeFromPara = newDenseMatrix(numNodes, dimension)
	}
	contextual := newDenseMatrix(numNodes, dimension)
	for i := 0; i < numNodes; i++ {
		switch {
		case nodeHasVector[i] && hasParaCtx[i]:
			for j := 0; j < dimension; j++ {
				contextual.set(i, j, 0.60*nodeVectors.at(i, j)+0.40*nodeFromPara.at(i, j))
			}
		case nodeHasVector[i]:
			copy(contextual.row(i), nodeVectors.row(i))
		case hasParaCtx[i]:
			copy(contextual.row(i), nodeFromPara.row(i))
		}
	}
	l2NormalizeRows(contextual)
	if normPropagation.nnz() > 0 {
		lambda := float32(s.config.NodeSmoothingLambda)
		neighbor := normPropagation.mulDense(contextual)
		for i := 0; i < contextual.rows; i++ {
			for j := 0; j < contextual.cols; j++ {
				contextual.set(i, j, (1-lambda)*contextual.at(i, j)+lambda*neighbor.at(i, j))
			}
		}
		l2NormalizeRows(contextual)
	}
	if numParagraphs == 0 || rawPN.nnz() == 0 {
		return contextual, paragraphVectors.clone()
	}
	rowSums := rawPN.sumRows()
	invRow := make([]float32, len(rowSums))
	for i, value := range rowSums {
		if value > 1e-8 {
			invRow[i] = float32(1.0 / float64(value))
		}
	}
	alignedCtx := contextual
	if pToNShift != nil {
		alignedCtx = contextual.clone()
		for i := 0; i < alignedCtx.rows; i++ {
			row := alignedCtx.row(i)
			for j := range row {
				row[j] += pToNShift[j]
			}
		}
	}
	paraGraphCtx := rawPN.scaleRows(invRow).mulDense(alignedCtx)
	_, hasGraphCtx := l2NormalizeRows(paraGraphCtx)
	beta := float32(s.config.GraphSmoothingBeta)
	smoothed := paragraphVectors.clone()
	for i := 0; i < numParagraphs; i++ {
		switch {
		case paragraphHasVector[i] && hasGraphCtx[i]:
			for j := 0; j < dimension; j++ {
				smoothed.set(i, j, (1-beta)*paragraphVectors.at(i, j)+beta*paraGraphCtx.at(i, j))
			}
		case !paragraphHasVector[i] && hasGraphCtx[i]:
			copy(smoothed.row(i), paraGraphCtx.row(i))
		}
	}
	l2NormalizeRows(smoothed)
	return contextual, smoothed
}

func meanMasked(matrix *denseMatrix, mask []bool) []float32 {
	out := make([]float32, matrix.cols)
	count := 0
	for i, ok := range mask {
		if !ok {
			continue
		}
		count++
		row := matrix.row(i)
		for j, value := range row {
			out[j] += value
		}
	}
	if count > 0 {
		for j := range out {
			out[j] /= float32(count)
		}
	}
	return out
}

func (s *TopicImportanceSolver) discoverSoftTopics(smoothedParaVecs *denseMatrix, validMask []bool) (*denseMatrix, *denseMatrix) {
	numParagraphs, dimension := smoothedParaVecs.rows, smoothedParaVecs.cols
	if numParagraphs == 0 {
		return newDenseMatrix(0, dimension), newDenseMatrix(0, 0)
	}
	valid := indicesWhere(validMask)
	if len(valid) == 0 {
		centroid := newDenseMatrix(1, dimension)
		resp := newDenseMatrix(numParagraphs, 1)
		for i := 0; i < numParagraphs; i++ {
			resp.set(i, 0, 1)
		}
		return centroid, resp
	}
	nValid := len(valid)
	var kTarget int
	if nValid <= 2 {
		kTarget = nValid
	} else {
		scaled := int(math.Round(math.Sqrt(float64(nValid) * s.config.TopicCountScale)))
		kTarget = minInt(nValid, maxInt(s.config.MinTopics, minInt(s.config.MaxTopics, scaled)))
	}
	validVecs := newDenseMatrix(nValid, dimension)
	for i, index := range valid {
		copy(validVecs.row(i), smoothedParaVecs.row(index))
	}
	rawMean := meanRow(validVecs, 0, nValid)
	coneSq := dotProduct(rawMean, rawMean)
	clusterAll := smoothedParaVecs
	clusterValid := validVecs
	if nValid >= 4 && coneSq > 0.20 {
		clusterAll = smoothedParaVecs.clone()
		for i := 0; i < clusterAll.rows; i++ {
			row := clusterAll.row(i)
			for j := range row {
				row[j] -= 0.88 * rawMean[j]
			}
		}
		l2NormalizeRows(clusterAll)
		clusterValid = newDenseMatrix(nValid, dimension)
		for i, index := range valid {
			copy(clusterValid.row(i), clusterAll.row(index))
		}
	}
	meanVec := normalizeVector(meanRow(clusterValid, 0, nValid))
	first := 0
	best := -math.MaxFloat64
	for i := 0; i < nValid; i++ {
		value := dotProduct(clusterValid.row(i), meanVec)
		if value > best {
			best = value
			first = i
		}
	}
	chosen := []int{first}
	minDist := make([]float64, nValid)
	for i := 0; i < nValid; i++ {
		minDist[i] = 1.0 - dotProduct(clusterValid.row(i), clusterValid.row(first))
	}
	for len(chosen) < kTarget {
		next := 0
		bestDist := minDist[0]
		for i := 1; i < nValid; i++ {
			if minDist[i] > bestDist {
				bestDist = minDist[i]
				next = i
			}
		}
		if bestDist <= 1e-5 {
			break
		}
		chosen = append(chosen, next)
		for i := 0; i < nValid; i++ {
			distance := 1.0 - dotProduct(clusterValid.row(i), clusterValid.row(next))
			if distance < minDist[i] {
				minDist[i] = distance
			}
		}
	}
	centroids := newDenseMatrix(len(chosen), dimension)
	for i, index := range chosen {
		copy(centroids.row(i), clusterValid.row(index))
	}
	l2NormalizeRows(centroids)
	baseTemp := math.Max(0.04, s.config.SoftTopicTemperature)
	prev := centroids.clone()
	for iteration := 0; iteration < maxInt(1, s.config.KMeansIterations); iteration++ {
		sims := clusterValid.multiply(centroids.transpose())
		simValues := make([]float64, len(sims.data))
		for i, value := range sims.data {
			simValues[i] = float64(value)
		}
		spread := 0.16
		if centroids.rows >= 2 {
			spread = populationStd(simValues)
		}
		effTemp := math.Max(0.025, baseTemp*math.Max(0.30, math.Min(2.20, spread/0.16)))
		resp := softmaxRows(simValues, nValid, centroids.rows, effTemp)
		mass := make([]float64, centroids.rows)
		for i := 0; i < nValid; i++ {
			for j := 0; j < centroids.rows; j++ {
				mass[j] += resp[i*centroids.rows+j]
			}
		}
		keep := make([]int, 0)
		maxMass, maxIndex := -1.0, 0
		for j, value := range mass {
			if value > 0.25 {
				keep = append(keep, j)
			}
			if value > maxMass {
				maxMass, maxIndex = value, j
			}
		}
		if len(keep) == 0 {
			keep = []int{maxIndex}
		}
		newCentroids := newDenseMatrix(len(keep), dimension)
		for i := 0; i < nValid; i++ {
			for pos, column := range keep {
				weight := float32(resp[i*centroids.rows+column])
				target := newCentroids.row(pos)
				source := clusterValid.row(i)
				for j := range target {
					target[j] += weight * source[j]
				}
			}
		}
		l2NormalizeRows(newCentroids)
		centroids = newCentroids
		if centroids.rows == prev.rows && centroids.cols == prev.cols {
			maxDiff := 0.0
			for i := range centroids.data {
				diff := math.Abs(float64(centroids.data[i] - prev.data[i]))
				if diff > maxDiff {
					maxDiff = diff
				}
			}
			if maxDiff < 1e-4 {
				break
			}
		}
		prev = centroids.clone()
	}
	allSims := clusterAll.multiply(centroids.transpose())
	allValues := make([]float64, len(allSims.data))
	for i, value := range allSims.data {
		allValues[i] = float64(value)
	}
	validAllValues := make([]float64, 0)
	for i, ok := range validMask {
		if !ok {
			continue
		}
		for j := 0; j < centroids.rows; j++ {
			validAllValues = append(validAllValues, float64(allSims.at(i, j)))
		}
	}
	allSpread := 0.16
	if centroids.rows >= 2 && len(validAllValues) > 0 {
		allSpread = populationStd(validAllValues)
	}
	finalTemp := math.Max(0.025, baseTemp*math.Max(0.30, math.Min(2.20, allSpread/0.16)))
	soft := softmaxRows(allValues, numParagraphs, centroids.rows, finalTemp)
	for i := range validMask {
		if validMask[i] {
			continue
		}
		for j := 0; j < centroids.rows; j++ {
			soft[i*centroids.rows+j] = 1.0 / float64(maxInt(1, centroids.rows))
		}
	}
	softMatrix := newDenseMatrix(numParagraphs, centroids.rows)
	for i := range softMatrix.data {
		softMatrix.data[i] = float32(soft[i])
	}
	weighted := softMatrix.clone()
	for i := 0; i < numParagraphs; i++ {
		if !validMask[i] {
			for j := 0; j < centroids.rows; j++ {
				weighted.set(i, j, 0)
			}
		}
	}
	rawCentroids := weighted.transpose().multiply(smoothedParaVecs)
	_, centroidValid := l2NormalizeRows(rawCentroids)
	for cid := 0; cid < rawCentroids.rows; cid++ {
		if !centroidValid[cid] && cid < centroids.rows {
			copy(rawCentroids.row(cid), centroids.row(cid))
		}
	}
	return rawCentroids, softMatrix
}
