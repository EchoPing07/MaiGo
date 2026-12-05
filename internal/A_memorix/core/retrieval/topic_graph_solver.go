package retrieval

import (
	"math"
	"sort"

	"MaiGo/internal/A_memorix/core/storage"

	"gonum.org/v1/gonum/blas"
	"gonum.org/v1/gonum/blas/blas32"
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

			neighbors, sims := searchNodeNeighbors(validVectors, topK)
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

func searchNodeNeighbors(validVectors *denseMatrix, topK int) ([][]int, [][]float64) {
	n := validVectors.rows
	neighbors := make([][]int, n)
	sims := make([][]float64, n)
	if n == 0 || topK < 1 {
		return neighbors, sims
	}
	if validVectors.cols == 0 {
		for i := 0; i < n; i++ {
			neighbors[i] = []int{i}
			sims[i] = []float64{1}
		}
		return neighbors, sims
	}
	k := minInt(topK, n)
	dim := validVectors.cols
	const blockRows = 256
	refMat := blas32.General{Data: validVectors.data, Rows: n, Cols: dim, Stride: dim}
	parallelFor(n, func(rangeStart, rangeEnd int) {
		type pair struct {
			idx   int
			score float32
		}
		simBuf := make([]float32, blockRows*n)
		topBuf := make([]pair, 0, k)
		for start := rangeStart; start < rangeEnd; start += blockRows {
			end := start + blockRows
			if end > rangeEnd {
				end = rangeEnd
			}
			rows := end - start
			left := blas32.General{Data: validVectors.data[start*dim : end*dim], Rows: rows, Cols: dim, Stride: dim}
			target := blas32.General{Data: simBuf[:rows*n], Rows: rows, Cols: n, Stride: n}
			blas32.Gemm(blas.NoTrans, blas.Trans, 1, left, refMat, 0, target)
			for r := 0; r < rows; r++ {
				rowSims := simBuf[r*n : (r+1)*n]
				topBuf = topBuf[:0]
				for j, score := range rowSims {
					if len(topBuf) < k {
						topBuf = append(topBuf, pair{idx: j, score: score})
						pos := len(topBuf) - 1
						for pos > 0 {
							parent := (pos - 1) / 2
							if topBuf[parent].score > topBuf[pos].score || (topBuf[parent].score == topBuf[pos].score && topBuf[parent].idx < topBuf[pos].idx) {
								topBuf[parent], topBuf[pos] = topBuf[pos], topBuf[parent]
								pos = parent
							} else {
								break
							}
						}
					} else if score > topBuf[0].score || (score == topBuf[0].score && j < topBuf[0].idx) {
						topBuf[0] = pair{idx: j, score: score}
						pos := 0
						for {
							leftChild := pos*2 + 1
							if leftChild >= k {
								break
							}
							worst := leftChild
							rightChild := leftChild + 1
							if rightChild < k && (topBuf[leftChild].score > topBuf[rightChild].score || (topBuf[leftChild].score == topBuf[rightChild].score && topBuf[leftChild].idx < topBuf[rightChild].idx)) {
								worst = rightChild
							}
							if topBuf[pos].score > topBuf[worst].score || (topBuf[pos].score == topBuf[worst].score && topBuf[pos].idx < topBuf[worst].idx) {
								topBuf[pos], topBuf[worst] = topBuf[worst], topBuf[pos]
								pos = worst
							} else {
								break
							}
						}
					}
				}
				sort.Slice(topBuf, func(a, b int) bool {
					if topBuf[a].score != topBuf[b].score {
						return topBuf[a].score > topBuf[b].score
					}
					return topBuf[a].idx < topBuf[b].idx
				})
				nbrRow := make([]int, len(topBuf))
				simRow := make([]float64, len(topBuf))
				for pos, item := range topBuf {
					nbrRow[pos] = item.idx
					simRow[pos] = float64(item.score)
				}
				neighbors[start+r] = nbrRow
				sims[start+r] = simRow
			}
		}
	})
	return neighbors, sims
}

func (s *TopicImportanceSolver) computeGraphSmoothedRepresentations(paragraphVectors *denseMatrix, paragraphHasVector []bool, nodeVectors *denseMatrix, nodeHasVector []bool, rawPN *csrMatrix, normPropagation *csrMatrix, dimension int, inPlace bool) (*denseMatrix, *denseMatrix) {
	numNodes := nodeVectors.rows
	numParagraphs := paragraphVectors.rows
	if numNodes == 0 {
		return newDenseMatrix(0, dimension), paragraphVectors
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
	nodeFromPara := newDenseMatrix(numNodes, dimension)
	hasParaCtx := make([]bool, numNodes)
	if numParagraphs > 0 && rawPN.nnz() > 0 {
		colSums := rawPN.sumCols()
		invCol := make([]float32, len(colSums))
		for i, value := range colSums {
			if value > 1e-8 {
				invCol[i] = float32(1.0 / float64(value))
			}
		}
		if pToNShift != nil {
			for p := 0; p < numParagraphs; p++ {
				indices, weights := rawPN.rowValues(p)
				source := paragraphVectors.row(p)
				for k, nodeIndex := range indices {
					target := nodeFromPara.row(int(nodeIndex))
					weight := weights[k]
					for d := 0; d < dimension; d++ {
						target[d] += weight * (source[d] - pToNShift[d])
					}
				}
			}
		} else {
			for p := 0; p < numParagraphs; p++ {
				indices, weights := rawPN.rowValues(p)
				source := paragraphVectors.row(p)
				for k, nodeIndex := range indices {
					target := nodeFromPara.row(int(nodeIndex))
					weight := weights[k]
					for d := 0; d < dimension; d++ {
						target[d] += weight * source[d]
					}
				}
			}
		}
		for u := 0; u < numNodes; u++ {
			row := nodeFromPara.row(u)
			if colSums[u] > 1e-8 {
				for d := range row {
					row[d] *= invCol[u]
				}
			}
		}
		_, hasParaCtx = l2NormalizeRows(nodeFromPara)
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
		return contextual, paragraphVectors
	}
	rowSums := rawPN.sumRows()
	invRow := make([]float32, len(rowSums))
	for i, value := range rowSums {
		if value > 1e-8 {
			invRow[i] = float32(1.0 / float64(value))
		}
	}
	beta := float32(s.config.GraphSmoothingBeta)
	smoothed := paragraphVectors
	if !inPlace {
		smoothed = paragraphVectors.clone()
	}
	parallelFor(numParagraphs, func(start, end int) {
		buffer := make([]float32, dimension)
		for p := start; p < end; p++ {
			indices, weights := rawPN.rowValues(p)
			if len(indices) == 0 {
				continue
			}
			clear(buffer)
			for k, nodeIndex := range indices {
				weight := weights[k] * invRow[p]
				target := contextual.row(int(nodeIndex))
				if pToNShift != nil {
					for d := 0; d < dimension; d++ {
						buffer[d] += weight * (target[d] + pToNShift[d])
					}
				} else {
					for d := 0; d < dimension; d++ {
						buffer[d] += weight * target[d]
					}
				}
			}
			norm := float32(vectorNorm(buffer))
			validCtx := norm > 1e-8
			if validCtx {
				invN := 1.0 / norm
				for d := range buffer {
					buffer[d] *= invN
				}
			}
			row := smoothed.row(p)
			switch {
			case paragraphHasVector[p] && validCtx:
				oneMinusBeta := 1 - beta
				for d := range row {
					row[d] = oneMinusBeta*row[d] + beta*buffer[d]
				}
			case !paragraphHasVector[p] && validCtx:
				copy(row, buffer)
			}
		}
	})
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

// discoverSoftTopics 使用球面软 EM 聚类提取软话题。
// 当启用去锥残差时，利用代数恒等式 (x_i - c)/||x_i - c|| · v = r_i * (x_i · v - c · v)
// 与 sum(w_i * (x_i - c)/||x_i - c||) = sum((w_i * r_i) * x_i) - sum(w_i * r_i) * c，
// 在不复制平滑段落矩阵的前提下全程通过多核 BLAS SGEMM/SGEMV 求解。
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

	rawMean := meanMasked(smoothedParaVecs, validMask)
	coneSq := dotProduct(rawMean, rawMean)
	useResidual := nValid >= 4 && coneSq > 0.20

	var coneShift []float32
	invNorm := make([]float32, numParagraphs)
	if useResidual {
		coneShift = make([]float32, dimension)
		for d := range coneShift {
			coneShift[d] = 0.88 * rawMean[d]
		}
		parallelFor(nValid, func(start, end int) {
			for local := start; local < end; local++ {
				row := valid[local]
				src := smoothedParaVecs.row(row)
				var sumSq float64
				for d := 0; d < dimension; d++ {
					diff := float64(src[d] - coneShift[d])
					sumSq += diff * diff
				}
				norm := math.Sqrt(sumSq)
				if norm > 1e-8 {
					invNorm[row] = float32(1.0 / norm)
				}
			}
		})
	} else {
		for _, row := range valid {
			invNorm[row] = 1
		}
	}

	// 计算有效向量的去锥归一化副本（仅在构造单个选中质心时按行调用）
	extractUnitRow := func(row int, out []float32) {
		src := smoothedParaVecs.row(row)
		if !useResidual {
			copy(out, src)
			return
		}
		inv := invNorm[row]
		if inv == 0 {
			clear(out)
			return
		}
		for d := 0; d < dimension; d++ {
			out[d] = (src[d] - coneShift[d]) * inv
		}
	}

	// 单向量点积：dots[row] = tilde(x_row) · v
	computeVectorDots := func(vec []float32) []float32 {
		dots := smoothedParaVecs.multiplyVector(vec)
		if useResidual {
			cDot := float32(dotProduct(coneShift, vec))
			for _, row := range valid {
				dots[row] = invNorm[row] * (dots[row] - cDot)
			}
		}
		return dots
	}

	// 计算均值方向 meanVec
	meanVec := make([]float32, dimension)
	if !useResidual {
		for _, row := range valid {
			src := smoothedParaVecs.row(row)
			for d := 0; d < dimension; d++ {
				meanVec[d] += src[d]
			}
		}
	} else {
		var invSum float64
		for _, row := range valid {
			inv := invNorm[row]
			if inv == 0 {
				continue
			}
			invSum += float64(inv)
			src := smoothedParaVecs.row(row)
			for d := 0; d < dimension; d++ {
				meanVec[d] += inv * src[d]
			}
		}
		scale := float32(invSum)
		for d := 0; d < dimension; d++ {
			meanVec[d] -= scale * coneShift[d]
		}
	}
	invNValid := float32(1.0 / float64(nValid))
	for d := range meanVec {
		meanVec[d] *= invNValid
	}
	meanVec = normalizeVector(meanVec)

	similarities := computeVectorDots(meanVec)
	first := 0
	best := -math.MaxFloat64
	for local, row := range valid {
		if float64(similarities[row]) > best {
			best = float64(similarities[row])
			first = local
		}
	}
	chosen := []int{first}
	minDist := make([]float64, nValid)
	probeVec := make([]float32, dimension)
	extractUnitRow(valid[first], probeVec)
	firstDots := computeVectorDots(probeVec)
	for local, row := range valid {
		minDist[local] = 1.0 - float64(firstDots[row])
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
		extractUnitRow(valid[next], probeVec)
		nextDots := computeVectorDots(probeVec)
		for local, row := range valid {
			distance := 1.0 - float64(nextDots[row])
			if distance < minDist[local] {
				minDist[local] = distance
			}
		}
	}

	centroids := newDenseMatrix(len(chosen), dimension)
	for i, local := range chosen {
		extractUnitRow(valid[local], centroids.row(i))
	}
	l2NormalizeRows(centroids)

	baseTemp := math.Max(0.04, s.config.SoftTopicTemperature)
	prev := centroids.clone()
	simsBuf := make([]float64, nValid*centroids.rows)
	allSimsBuf := make([]float32, numParagraphs*centroids.rows)

	for iteration := 0; iteration < maxInt(1, s.config.KMeansIterations); iteration++ {
		kCur := centroids.rows
		allSims := &denseMatrix{rows: numParagraphs, cols: kCur, data: allSimsBuf[:numParagraphs*kCur]}
		smoothedParaVecs.multiplyTransBInto(centroids, allSims)
		sims := simsBuf[:nValid*kCur]
		if useResidual {
			cDots := make([]float32, kCur)
			for c := 0; c < kCur; c++ {
				cDots[c] = float32(dotProduct(coneShift, centroids.row(c)))
			}
			parallelFor(nValid, func(start, end int) {
				for local := start; local < end; local++ {
					row := valid[local]
					inv := invNorm[row]
					srcRow := allSims.row(row)
					base := local * kCur
					for c := 0; c < kCur; c++ {
						sims[base+c] = float64(inv * (srcRow[c] - cDots[c]))
					}
				}
			})
		} else {
			parallelFor(nValid, func(start, end int) {
				for local := start; local < end; local++ {
					row := valid[local]
					srcRow := allSims.row(row)
					base := local * kCur
					for c := 0; c < kCur; c++ {
						sims[base+c] = float64(srcRow[c])
					}
				}
			})
		}

		spread := 0.16
		if kCur >= 2 {
			spread = populationStd(sims)
		}
		effTemp := math.Max(0.025, baseTemp*math.Max(0.30, math.Min(2.20, spread/0.16)))
		softmaxRowsInPlace(sims, nValid, kCur, effTemp)
		resp := sims

		mass := make([]float64, kCur)
		for local := 0; local < nValid; local++ {
			base := local * kCur
			for c := 0; c < kCur; c++ {
				mass[c] += resp[base+c]
			}
		}
		keep := make([]int, 0, kCur)
		maxMass, maxIndex := -1.0, 0
		for c, value := range mass {
			if value > 0.25 {
				keep = append(keep, c)
			}
			if value > maxMass {
				maxMass, maxIndex = value, c
			}
		}
		if len(keep) == 0 {
			keep = []int{maxIndex}
		}

		// 按输入行切分单趟扫描 smoothedParaVecs，消除转置矩阵分配并将 RAM 带宽降至 1x
		keepCount := len(keep)
		wSum := make([]float64, keepCount)
		if useResidual {
			for local, row := range valid {
				inv := float64(invNorm[row])
				if inv == 0 {
					continue
				}
				base := local * kCur
				for pos, col := range keep {
					wSum[pos] += resp[base+col] * inv
				}
			}
		}
		newCentroids := weightedSumRows(nValid, keepCount, dimension, func(start, end int, localOut []float32) {
			for local := start; local < end; local++ {
				row := valid[local]
				src := smoothedParaVecs.row(row)
				base := local * kCur
				if useResidual {
					inv := invNorm[row]
					if inv == 0 {
						continue
					}
					for pos, col := range keep {
						if w := float32(resp[base+col]) * inv; w != 0 {
							storage.AxpyFloat32(localOut[pos*dimension:(pos+1)*dimension], src, w)
						}
					}
				} else {
					for pos, col := range keep {
						if w := float32(resp[base+col]); w != 0 {
							storage.AxpyFloat32(localOut[pos*dimension:(pos+1)*dimension], src, w)
						}
					}
				}
			}
		})
		if useResidual {
			for pos := range keep {
				scale := float32(wSum[pos])
				if scale == 0 {
					continue
				}
				storage.AxpyFloat32(newCentroids.row(pos), coneShift, -scale)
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

	kFinal := centroids.rows
	soft := smoothedParaVecs.multiplyTransB(centroids)
	if useResidual {
		cDots := make([]float32, kFinal)
		for c := 0; c < kFinal; c++ {
			cDots[c] = float32(dotProduct(coneShift, centroids.row(c)))
		}
		parallelFor(nValid, func(start, end int) {
			for local := start; local < end; local++ {
				row := valid[local]
				inv := invNorm[row]
				dst := soft.row(row)
				for c := 0; c < kFinal; c++ {
					dst[c] = inv * (dst[c] - cDots[c])
				}
			}
		})
	}
	allSpread := 0.16
	if kFinal >= 2 && nValid > 0 {
		allSpread = populationStdDenseMasked(soft, valid)
	}
	finalTemp := math.Max(0.025, baseTemp*math.Max(0.30, math.Min(2.20, allSpread/0.16)))
	parallelFor(nValid, func(start, end int) {
		rowValues := make([]float64, kFinal)
		for local := start; local < end; local++ {
			row := valid[local]
			dst := soft.row(row)
			for c := 0; c < kFinal; c++ {
				rowValues[c] = float64(dst[c])
			}
			softmaxRowsInPlace(rowValues, 1, kFinal, finalTemp)
			for c := 0; c < kFinal; c++ {
				dst[c] = float32(rowValues[c])
			}
		}
	})
	uniform := float32(1.0 / float64(maxInt(1, kFinal)))
	for row := 0; row < numParagraphs; row++ {
		if validMask[row] {
			continue
		}
		dst := soft.row(row)
		for c := 0; c < kFinal; c++ {
			dst[c] = uniform
		}
	}

	// 计算原始空间的话题质心：按输入行切分单趟扫描 smoothedParaVecs
	rawCentroids := weightedSumRows(nValid, kFinal, dimension, func(start, end int, localOut []float32) {
		for local := start; local < end; local++ {
			row := valid[local]
			src := smoothedParaVecs.row(row)
			wRow := soft.row(row)
			for c := 0; c < kFinal; c++ {
				if w := wRow[c]; w != 0 {
					storage.AxpyFloat32(localOut[c*dimension:(c+1)*dimension], src, w)
				}
			}
		}
	})
	_, centroidValid := l2NormalizeRows(rawCentroids)
	for c := 0; c < rawCentroids.rows; c++ {
		if !centroidValid[c] && c < centroids.rows {
			copy(rawCentroids.row(c), centroids.row(c))
		}
	}
	return rawCentroids, soft
}
