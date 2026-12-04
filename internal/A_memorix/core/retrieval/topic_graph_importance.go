package retrieval

import (
	"math"
	"sync"
)

func (s *TopicImportanceSolver) solveTopicImportance(topicCentroids *denseMatrix, softResponsibilities *denseMatrix, paragraphHashes []string, paragraphVectors *denseMatrix, paragraphHasVector []bool, paragraphFreshness []float32, smoothedParaVecs *denseMatrix, nodeNames []string, nodeVectors *denseMatrix, nodeHasVector []bool, contextualNodeVecs *denseMatrix, nodeIDF []float32, relationEndpoints [][2]int32, relationWeights []float32, relationVectors *denseMatrix, relationHasVector []bool, paragraphNodeMatrix *csrMatrix, paragraphRelationMatrix *csrMatrix, colStochastic *csrMatrix, danglingMask []bool, queryConeShift []float32, dimension int) ([]float32, *denseMatrix, *denseMatrix, *denseMatrix, []TopicClusterSummary) {
	numParagraphs := len(paragraphHashes)
	numNodes := len(nodeNames)
	topicCount := topicCentroids.rows
	if topicCount == 0 || numParagraphs == 0 {
		return make([]float32, numNodes), newDenseMatrix(numNodes, 0), newDenseMatrix(numParagraphs, 0), newDenseMatrix(0, dimension), nil
	}
	var globalPR []float32
	nodeTopicImportance := newDenseMatrix(numNodes, topicCount)
	if numNodes > 0 {
		rawAffinity := contextualNodeVecs.multiply(topicCentroids.transpose())
		specAffinity := newDenseMatrix(numNodes, topicCount)
		for i := 0; i < numNodes; i++ {
			row := make([]float64, topicCount)
			for j := 0; j < topicCount; j++ {
				row[j] = float64(rawAffinity.at(i, j))
			}
			base := 0.0
			if topicCount > 1 {
				base = math.Max(0, median(row))
				meanPos := 0.0
				for _, value := range row {
					meanPos += math.Max(0, value-base)
				}
				meanPos /= float64(topicCount)
				for j, value := range row {
					specAffinity.set(i, j, float32(math.Max(0, value-base-0.50*meanPos)))
				}
			} else {
				for j, value := range row {
					specAffinity.set(i, j, float32(math.Max(0, value)))
				}
			}
		}
		bipartiteNorm := newDenseMatrix(numNodes, topicCount)
		if paragraphNodeMatrix.nnz() > 0 {
			bipartite := paragraphNodeMatrix.transposeMulDense(softResponsibilities)
			spec := newDenseMatrix(numNodes, topicCount)
			for i := 0; i < numNodes; i++ {
				if topicCount > 1 {
					row := make([]float64, topicCount)
					for j := 0; j < topicCount; j++ {
						row[j] = float64(bipartite.at(i, j))
					}
					med := median(row)
					for j, value := range row {
						spec.set(i, j, float32(math.Max(0, value-med)))
					}
				} else {
					for j := 0; j < topicCount; j++ {
						spec.set(i, j, float32(math.Max(0, float64(bipartite.at(i, j)))))
					}
				}
			}
			for j := 0; j < topicCount; j++ {
				maximum := float32(0)
				for i := 0; i < numNodes; i++ {
					if spec.at(i, j) > maximum {
						maximum = spec.at(i, j)
					}
				}
				if maximum > 1e-8 {
					for i := 0; i < numNodes; i++ {
						bipartiteNorm.set(i, j, spec.at(i, j)/maximum)
					}
				}
			}
		}
		seed := newDenseMatrix(numNodes, topicCount)
		for i := 0; i < numNodes; i++ {
			for j := 0; j < topicCount; j++ {
				spec := float64(specAffinity.at(i, j))
				bip := float64(bipartiteNorm.at(i, j))
				seed.set(i, j, float32((spec*spec+0.35*bip*bip)*float64(nodeIDF[i])))
			}
		}
		for j := 0; j < topicCount; j++ {
			sum := 0.0
			for i := 0; i < numNodes; i++ {
				sum += float64(seed.at(i, j))
			}
			if sum <= 1e-10 {
				fallback := make([]float64, numNodes)
				fbSum := 0.0
				for i := 0; i < numNodes; i++ {
					value := math.Max(0, float64(rawAffinity.at(i, j)))
					fallback[i] = value * value * float64(nodeIDF[i])
					fbSum += fallback[i]
				}
				for i := 0; i < numNodes; i++ {
					if fbSum > 1e-10 {
						seed.set(i, j, float32(fallback[i]/fbSum))
					} else {
						seed.set(i, j, float32(1.0/float64(numNodes)))
					}
				}
			} else {
				for i := 0; i < numNodes; i++ {
					seed.set(i, j, float32(float64(seed.at(i, j))/sum))
				}
			}
		}
		personalization := newDenseMatrix(numNodes, topicCount+1)
		for i := 0; i < numNodes; i++ {
			personalization.set(i, 0, float32(1.0/float64(numNodes)))
			for j := 0; j < topicCount; j++ {
				personalization.set(i, j+1, seed.at(i, j))
			}
		}
		pi := personalization.clone()
		damping := s.config.PPRDamping
		for iteration := 0; iteration < maxInt(1, s.config.PPRMaxIterations); iteration++ {
			danglingMass := make([]float64, topicCount+1)
			for i, dangling := range danglingMask {
				if !dangling {
					continue
				}
				for j := 0; j < topicCount+1; j++ {
					danglingMass[j] += float64(pi.at(i, j))
				}
			}
			walk := colStochastic.mulDense(pi)
			for i := 0; i < walk.rows; i++ {
				for j := 0; j < walk.cols; j++ {
					walk.set(i, j, walk.at(i, j)+personalization.at(i, j)*float32(danglingMass[j]))
				}
			}
			next := newDenseMatrix(pi.rows, pi.cols)
			for i := 0; i < pi.rows; i++ {
				for j := 0; j < pi.cols; j++ {
					next.set(i, j, float32(damping)*walk.at(i, j)+float32(1-damping)*personalization.at(i, j))
				}
			}
			diff := 0.0
			for j := 0; j < pi.cols; j++ {
				sum := 0.0
				for i := 0; i < pi.rows; i++ {
					sum += math.Abs(float64(next.at(i, j) - pi.at(i, j)))
				}
				if sum > diff {
					diff = sum
				}
			}
			pi = next
			if diff < s.config.PPRTolerance {
				break
			}
		}
		globalPR = make([]float32, numNodes)
		gamma := s.config.HubDebiasGamma
		for i := 0; i < numNodes; i++ {
			globalPR[i] = float32(math.Max(float64(pi.at(i, 0)), 1e-12))
		}
		for i := 0; i < numNodes; i++ {
			denom := math.Pow(float64(globalPR[i]), gamma) + 1e-6
			for j := 0; j < topicCount; j++ {
				value := math.Max(0, float64(pi.at(i, j+1))) / denom * float64(nodeIDF[i])
				nodeTopicImportance.set(i, j, float32(value))
			}
		}
		for j := 0; j < topicCount; j++ {
			maximum := float32(0)
			for i := 0; i < numNodes; i++ {
				if nodeTopicImportance.at(i, j) > maximum {
					maximum = nodeTopicImportance.at(i, j)
				}
			}
			if maximum > 1e-10 {
				for i := 0; i < numNodes; i++ {
					nodeTopicImportance.set(i, j, nodeTopicImportance.at(i, j)/maximum)
				}
			} else {
				for i := 0; i < numNodes; i++ {
					nodeTopicImportance.set(i, j, 0)
				}
			}
		}
	} else {
		globalPR = make([]float32, 0)
	}

	topicQueryCentroids := newDenseMatrix(topicCount, dimension)
	validPCount := 0
	for _, valid := range paragraphHasVector {
		if valid {
			validPCount++
		}
	}
	pConeShift := make([]float32, dimension)
	if validPCount >= 4 {
		meanP := meanMasked(paragraphVectors, paragraphHasVector)
		if dotProduct(meanP, meanP) > 0.14 {
			for i := range pConeShift {
				pConeShift[i] = 0.88 * meanP[i]
			}
		}
	}
	var resN *denseMatrix
	if numNodes > 0 {
		resN = nodeVectors.clone()
		for i := 0; i < resN.rows; i++ {
			row := resN.row(i)
			for j := range row {
				row[j] -= queryConeShift[j]
			}
		}
		l2NormalizeRows(resN)
	} else {
		resN = nodeVectors
	}
	for t := 0; t < topicCount; t++ {
		acc := make([]float32, dimension)
		weightSum := 0.0
		partialAcc := make([][]float32, 0)
		partialSum := make([]float64, 0)
		var partialMu sync.Mutex
		parallelFor(numParagraphs, func(start, end int) {
			localAcc := make([]float32, dimension)
			localSum := 0.0
			localBuffer := make([]float32, dimension)
			for i := start; i < end; i++ {
				if !paragraphHasVector[i] {
					continue
				}
				weight := float64(softResponsibilities.at(i, t))
				localSum += weight
				copy(localBuffer, paragraphVectors.row(i))
				for j := range localBuffer {
					localBuffer[j] -= pConeShift[j]
				}
				norm := float32(vectorNorm(localBuffer))
				if norm > 1e-8 {
					for j := range localBuffer {
						localBuffer[j] /= norm
					}
				} else {
					for j := range localBuffer {
						localBuffer[j] = 0
					}
				}
				for j := range localAcc {
					localAcc[j] += float32(weight * float64(localBuffer[j]))
				}
			}
			partialMu.Lock()
			partialAcc = append(partialAcc, localAcc)
			partialSum = append(partialSum, localSum)
			partialMu.Unlock()
		})
		for i := range partialAcc {
			weightSum += partialSum[i]
			for j := range acc {
				acc[j] += partialAcc[i][j]
			}
		}
		if weightSum > 1e-8 {
			for j := range acc {
				acc[j] = float32(float64(acc[j]) / weightSum)
			}
		}
		if numNodes > 0 {
			weights := make([]float32, numNodes)
			anyValid := false
			for i := 0; i < numNodes; i++ {
				if nodeHasVector[i] {
					weights[i] = nodeTopicImportance.at(i, t)
					anyValid = true
				}
			}
			if anyValid {
				topN := minInt(8, numNodes)
				order := sortIndicesDescending(weights)
				selected := order[:topN]
				topSum := 0.0
				for _, index := range selected {
					topSum += float64(weights[index])
				}
				if topSum > 1e-8 {
					for _, index := range selected {
						weight := float32(float64(weights[index]) / topSum)
						row := resN.row(index)
						for j := range acc {
							acc[j] += 0.50 * weight * row[j]
						}
					}
				}
			}
		}
		norm := vectorNorm(acc)
		if norm > 1e-8 {
			for j := range acc {
				topicQueryCentroids.set(t, j, float32(float64(acc[j])/norm))
			}
		} else {
			copy(topicQueryCentroids.row(t), topicCentroids.row(t))
		}
	}

	numRelations := len(relationEndpoints)
	relTopicImportance := newDenseMatrix(numRelations, topicCount)
	if numRelations > 0 && numNodes > 0 {
		endpointImportance := newDenseMatrix(numRelations, topicCount)
		for r := 0; r < numRelations; r++ {
			u, v := relationEndpoints[r][0], relationEndpoints[r][1]
			for t := 0; t < topicCount; t++ {
				uImp, vImp := 0.0, 0.0
				if u >= 0 && int(u) < numNodes {
					uImp = float64(nodeTopicImportance.at(int(u), t))
				}
				if v >= 0 && int(v) < numNodes {
					vImp = float64(nodeTopicImportance.at(int(v), t))
				}
				endpointImportance.set(r, t, float32(0.5*(uImp+vImp)))
			}
		}
		if anyTrue(relationHasVector) {
			resR := relationVectors.clone()
			for i := 0; i < resR.rows; i++ {
				row := resR.row(i)
				for j := range row {
					row[j] -= queryConeShift[j]
				}
			}
			l2NormalizeRows(resR)
			rawRelSem := resR.multiply(topicQueryCentroids.transpose())
			relSem := newDenseMatrix(numRelations, topicCount)
			for r := 0; r < numRelations; r++ {
				if topicCount > 1 {
					values := make([]float64, topicCount)
					for t := 0; t < topicCount; t++ {
						values[t] = float64(rawRelSem.at(r, t))
					}
					base := math.Max(0, math.Min(0.88, median(values)))
					for t, value := range values {
						relSem.set(r, t, float32(math.Max(0, (value-base)/math.Max(0.12, 1-base))))
					}
				} else {
					relSem.set(r, 0, float32(math.Max(0, float64(rawRelSem.at(r, 0)))))
				}
			}
			for r := 0; r < numRelations; r++ {
				weight := float64(relationWeights[r])
				for t := 0; t < topicCount; t++ {
					value := (0.65*float64(endpointImportance.at(r, t)) + 0.35*float64(relSem.at(r, t))) * weight
					relTopicImportance.set(r, t, float32(value))
				}
			}
		} else {
			for r := 0; r < numRelations; r++ {
				weight := float64(relationWeights[r])
				for t := 0; t < topicCount; t++ {
					relTopicImportance.set(r, t, endpointImportance.at(r, t)*float32(weight))
				}
			}
		}
	}

	paraGraphImp := newDenseMatrix(numParagraphs, topicCount)
	if numNodes > 0 && paragraphNodeMatrix.nnz() > 0 {
		addDense(paraGraphImp, paragraphNodeMatrix.mulDense(nodeTopicImportance))
	}
	if numRelations > 0 && paragraphRelationMatrix.nnz() > 0 {
		rowSums := paragraphRelationMatrix.sumRows()
		inv := make([]float32, len(rowSums))
		for i, value := range rowSums {
			if value > 1e-8 {
				inv[i] = float32(1.0 / math.Sqrt(float64(value)))
			}
		}
		scaled := paragraphRelationMatrix.scaleRows(inv).mulDense(relTopicImportance)
		for i := range paraGraphImp.data {
			paraGraphImp.data[i] += 0.65 * scaled.data[i]
		}
	}
	normalizeColumns(paraGraphImp)

	rawParaSem := smoothedParaVecs.multiply(topicCentroids.transpose())
	paraSem := newDenseMatrix(numParagraphs, topicCount)
	for i := 0; i < numParagraphs; i++ {
		if topicCount > 1 {
			values := make([]float64, topicCount)
			for t := 0; t < topicCount; t++ {
				values[t] = float64(rawParaSem.at(i, t))
			}
			base := math.Max(0, math.Min(0.88, median(values)))
			for t, value := range values {
				paraSem.set(i, t, float32(math.Max(0, (value-base)/math.Max(0.12, 1-base))))
			}
		} else {
			paraSem.set(i, 0, float32(math.Max(0, float64(rawParaSem.at(i, 0)))))
		}
	}
	for i := 0; i < numParagraphs; i++ {
		for t := 0; t < topicCount; t++ {
			paraSem.set(i, t, 0.65*paraSem.at(i, t)+0.35*softResponsibilities.at(i, t))
		}
	}
	normalizeColumns(paraSem)

	combined := paraSem
	if numNodes > 0 && (paragraphNodeMatrix.nnz() > 0 || paragraphRelationMatrix.nnz() > 0) {
		ratio := float32(s.config.ParagraphGraphImportanceRatio)
		combined = newDenseMatrix(numParagraphs, topicCount)
		for i := range combined.data {
			combined.data[i] = ratio*paraGraphImp.data[i] + (1-ratio)*paraSem.data[i]
		}
	}
	for i := 0; i < numParagraphs; i++ {
		fresh := float32(1)
		if i < len(paragraphFreshness) {
			fresh = paragraphFreshness[i]
		}
		for t := 0; t < topicCount; t++ {
			combined.set(i, t, combined.at(i, t)*fresh)
		}
	}
	normalizeColumns(combined)

	summaries := make([]TopicClusterSummary, 0, topicCount)
	for t := 0; t < topicCount; t++ {
		mass := 0.0
		for i := 0; i < numParagraphs; i++ {
			mass += float64(softResponsibilities.at(i, t))
		}
		topEntities := []string{}
		if numNodes > 0 {
			scores := make([]float32, numNodes)
			for i := 0; i < numNodes; i++ {
				scores[i] = nodeTopicImportance.at(i, t)
			}
			for _, index := range sortIndicesDescending(scores)[:minInt(5, numNodes)] {
				if scores[index] > 1e-4 {
					topEntities = append(topEntities, nodeNames[index])
				}
			}
		}
		topParagraphs := []string{}
		paraScores := make([]float32, numParagraphs)
		for i := 0; i < numParagraphs; i++ {
			paraScores[i] = combined.at(i, t)
		}
		for _, index := range sortIndicesDescending(paraScores)[:minInt(3, numParagraphs)] {
			if paraScores[index] > 0 {
				topParagraphs = append(topParagraphs, paragraphHashes[index])
			}
		}
		summaries = append(summaries, TopicClusterSummary{
			TopicID: t, EffectiveParagraphMass: math.Round(mass*1000) / 1000,
			TopEntities: topEntities, TopParagraphHashes: topParagraphs,
		})
	}
	return globalPR, nodeTopicImportance, combined, topicQueryCentroids, summaries
}

func addDense(target, source *denseMatrix) {
	for i := range target.data {
		if i < len(source.data) {
			target.data[i] += source.data[i]
		}
	}
}

func normalizeColumns(matrix *denseMatrix) {
	if matrix.rows == 0 || matrix.cols == 0 {
		return
	}
	for j := 0; j < matrix.cols; j++ {
		maximum := float32(0)
		for i := 0; i < matrix.rows; i++ {
			if matrix.at(i, j) > maximum {
				maximum = matrix.at(i, j)
			}
		}
		if maximum > 1e-10 {
			for i := 0; i < matrix.rows; i++ {
				matrix.set(i, j, matrix.at(i, j)/maximum)
			}
		} else {
			for i := 0; i < matrix.rows; i++ {
				matrix.set(i, j, 0)
			}
		}
	}
}

func hasBool(values []bool, index int) bool {
	return index >= 0 && index < len(values) && values[index]
}

func anyTrue(values []bool) bool {
	for _, value := range values {
		if value {
			return true
		}
	}
	return false
}
