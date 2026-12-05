package retrieval

import (
	"math"
	"sort"
	"strings"

	"MaiGo/internal/A_memorix/core/storage"
)

func estimateQueryNullDistribution(queryVecs, probeVecs *denseMatrix, fallback [2]float64, probeCSLSBias []float32, cslsWeight float64) ([]float32, []float32) {
	numQueries := queryVecs.rows
	mu := make([]float32, numQueries)
	sigma := make([]float32, numQueries)
	if probeVecs.rows < 4 {
		for i := range mu {
			mu[i] = float32(fallback[0])
			sigma[i] = float32(math.Max(0.03, fallback[1]))
		}
		return mu, sigma
	}
	probeCount := probeVecs.rows
	sims := make([]float64, numQueries*probeCount)
	for i := 0; i < numQueries; i++ {
		q := queryVecs.row(i)
		for j := 0; j < probeCount; j++ {
			value := dotProduct(q, probeVecs.row(j))
			if len(probeCSLSBias) == probeCount && cslsWeight > 0 {
				value -= cslsWeight * float64(probeCSLSBias[j])
			}
			sims[i*probeCount+j] = value
		}
	}
	q38 := quantilesPerRow(sims, numQueries, probeCount, 0.38)
	q58 := quantilesPerRow(sims, numQueries, probeCount, 0.58)
	for i := 0; i < numQueries; i++ {
		row := sims[i*probeCount : (i+1)*probeCount]
		bulk := make([]float64, 0, len(row))
		for _, value := range row {
			if value <= q58[i]+1e-7 {
				bulk = append(bulk, value)
			}
		}
		var rawBulkStd float64
		if len(bulk) >= 3 {
			med := median(bulk)
			abs := make([]float64, len(bulk))
			for k, value := range bulk {
				abs[k] = math.Abs(value - med)
			}
			mad := median(abs)
			rawBulkStd = math.Max(1.4826*mad, populationStd(bulk)) / 0.675
		} else {
			rawBulkStd = fallback[1]
		}
		headroom := math.Max(0.15, 1.0-math.Max(0, q38[i]))
		popStd := fallback[1]
		if rawBulkStd <= 1e-3 {
			sigma[i] = float32(0.055 * headroom)
			mu[i] = float32(q38[i])
			continue
		}
		if popStd > 1e-3 {
			eb := math.Sqrt(0.50*rawBulkStd*rawBulkStd + 0.50*popStd*popStd)
			sigma[i] = float32(math.Max(0.012*headroom, math.Max(0.90*popStd, eb)))
		} else {
			sigma[i] = float32(math.Max(0.012*headroom, rawBulkStd))
		}
		mu[i] = float32(q38[i] + 0.305*float64(sigma[i]))
	}
	return mu, sigma
}

func evtNoiseCeiling(poolSize int, scale float64, numQueries, probeCount int, alpha float64) float64 {
	if numQueries < 1 {
		numQueries = 1
	}
	effPool := math.Pow(float64(maxInt(4, poolSize)), 0.82)
	effTrials := math.Max(4.0, float64(numQueries)*effPool)
	tailP := math.Min(0.20, math.Max(1e-8, alpha/effTrials))
	twoNegLnP := -2.0 * math.Log(tailP)
	zAlpha := math.Sqrt(math.Max(1.80, twoNegLnP-math.Log(math.Max(1.0, 3.14159265*twoNegLnP))))
	nuEff := math.Max(14.0, 0.75*float64(maxInt(8, probeCount)))
	tAlpha := zAlpha + (zAlpha*zAlpha*zAlpha+zAlpha)/(4.0*nuEff)
	return scale * tAlpha
}

func computeTemporalFreshness(timestamps []float64, strength float64) []float32 {
	n := len(timestamps)
	out := make([]float32, n)
	if n == 0 || strength <= 0 {
		for i := range out {
			out[i] = 1
		}
		return out
	}
	validCount := 0
	tMin, tMax := math.Inf(1), math.Inf(-1)
	for _, value := range timestamps {
		if value > 0 {
			validCount++
			tMin = math.Min(tMin, value)
			tMax = math.Max(tMax, value)
		}
	}
	if validCount < 2 {
		for i := range out {
			out[i] = 1
		}
		return out
	}
	span := tMax - tMin
	if span <= 5.0 {
		for i := range out {
			out[i] = 1
		}
		return out
	}
	spanMaturity := math.Min(1.0, span/600.0)
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return timestamps[order[i]] < timestamps[order[j]] })
	ranks := make([]float32, n)
	for rank, index := range order {
		if n > 1 {
			ranks[index] = float32(float64(rank) / float64(n-1))
		}
	}
	effS := math.Max(0, math.Min(0.40, strength)) * spanMaturity
	for i, value := range timestamps {
		if value > 0 {
			spanNorm := math.Max(0, math.Min(1, (value-tMin)/span))
			blended := 0.5*spanNorm + 0.5*float64(ranks[i])
			out[i] = float32((1.0 - effS) + effS*blended)
		} else {
			out[i] = float32(1.0 - 0.5*effS)
		}
	}
	return out
}

func isSpecificLiteralPattern(pattern string, df float64, numParagraphs int) bool {
	clean := strings.ToLower(strings.TrimSpace(pattern))
	if len([]rune(clean)) < 2 {
		return false
	}
	if _, ok := topicGenericStopEntities[clean]; ok {
		return false
	}
	if topicPureNoisePattern.MatchString(clean) || topicRepeatedLaugh.MatchString(clean) {
		return false
	}
	if len([]rune(clean)) == 2 && numParagraphs >= 8 && df > math.Max(3.0, 0.35*float64(numParagraphs)) {
		return false
	}
	return true
}

func hasConflictingSlotTokens(left, right string) bool {
	leftTokens := topicSlotConflict.FindAllString(strings.ToLower(left), -1)
	if len(leftTokens) == 0 {
		return false
	}
	rightTokens := topicSlotConflict.FindAllString(strings.ToLower(right), -1)
	if len(rightTokens) == 0 {
		return false
	}
	leftSet := make(map[string]struct{}, len(leftTokens))
	for _, token := range leftTokens {
		leftSet[token] = struct{}{}
	}
	rightSet := make(map[string]struct{}, len(rightTokens))
	for _, token := range rightTokens {
		rightSet[token] = struct{}{}
	}
	if len(leftSet) != len(rightSet) {
		return true
	}
	for token := range leftSet {
		if _, ok := rightSet[token]; !ok {
			return true
		}
	}
	return false
}

func computeCSLSItemBias(itemVectors *denseMatrix, itemValid []bool, refProbes *denseMatrix) []float32 {
	out := make([]float32, itemVectors.rows)
	if itemVectors.rows == 0 || refProbes.rows < 4 {
		return out
	}
	validCount := 0
	for _, valid := range itemValid {
		if valid {
			validCount++
		}
	}
	if validCount < 3 {
		return out
	}
	itemBg := make([]float64, itemVectors.rows)
	probeCount := refProbes.rows
	parallelFor(itemVectors.rows, func(rangeStart, rangeEnd int) {
		scratch := make([]float64, probeCount)
		var batch [4]float32
		for i := rangeStart; i < rangeEnd; i++ {
			if !itemValid[i] {
				continue
			}
			row := itemVectors.row(i)
			j := 0
			for ; j+3 < probeCount; j += 4 {
				storage.DotFloat32Batch4(row, refProbes.row(j), refProbes.row(j+1), refProbes.row(j+2), refProbes.row(j+3), &batch)
				scratch[j] = float64(batch[0])
				scratch[j+1] = float64(batch[1])
				scratch[j+2] = float64(batch[2])
				scratch[j+3] = float64(batch[3])
			}
			for ; j < probeCount; j++ {
				scratch[j] = float64(storage.DotFloat32(row, refProbes.row(j)))
			}
			sort.Float64s(scratch)
			itemBg[i] = quantileSorted(scratch, 0.45)
		}
	})
	validBg := make([]float64, 0, validCount)
	for i, valid := range itemValid {
		if valid {
			validBg = append(validBg, itemBg[i])
		}
	}
	center := median(validBg)
	for i, valid := range itemValid {
		if !valid {
			continue
		}
		out[i] = float32(math.Max(-0.10, math.Min(0.14, itemBg[i]-center)))
	}
	return out
}

func estimateTailSkewnessFactor(values []float64) (float64, float64, float64) {
	if len(values) == 0 {
		return 0, 0.08, 1
	}
	if len(values) < 8 {
		return median(values), math.Max(0.055, populationStd(values)), 1
	}
	q38 := quantile(values, 0.38)
	upper := quantile(values, 0.58)
	bulk := make([]float64, 0, len(values))
	for _, value := range values {
		if value <= upper+1e-7 {
			bulk = append(bulk, value)
		}
	}
	var rawBulkStd float64
	if len(bulk) >= 4 {
		med := median(bulk)
		abs := make([]float64, len(bulk))
		for i, value := range bulk {
			abs[i] = math.Abs(value - med)
		}
		rawBulkStd = math.Max(1.4826*median(abs), populationStd(bulk)) / 0.675
	} else {
		rawBulkStd = populationStd(values)
	}
	headroom := math.Max(0.15, 1.0-math.Max(0, q38))
	var mu, sigma float64
	if rawBulkStd <= 1e-3 {
		sigma = 0.055 * headroom
		mu = q38
	} else {
		sigma = math.Max(0.012*headroom, rawBulkStd)
		mu = q38 + 0.28*rawBulkStd
	}
	tail := 1.0
	if len(values) >= 16 && rawBulkStd > 1e-3 {
		q90 := quantile(values, 0.90)
		span := (q90 - q38) / sigma
		tail = math.Max(0.94, math.Min(1.22, span/1.5871))
	}
	return mu, sigma, tail
}

func fetchVectorsMatrix(store TopicGraphVectorStore, ids []string, dimension int, typedPrefix string) (*denseMatrix, []bool) {
	matrix := newDenseMatrix(len(ids), dimension)
	valid := make([]bool, len(ids))
	if len(ids) == 0 || store == nil || dimension <= 0 {
		return matrix, valid
	}
	if directStore, ok := store.(topicGraphDirectFillStore); ok {
		if err := directStore.FillVectorsByIDs(ids, typedPrefix, matrix.data, valid, dimension); err == nil {
			return matrix, valid
		}
	}
	position := make(map[string]int, len(ids))
	for i, id := range ids {
		position[id] = i
	}
	if typedPrefix == "" {
		_ = store.IterVectorsByIDs(ids, 1024, func(batch map[string][]float32) error {
			for key, vector := range batch {
				if pos, ok := position[key]; ok && len(vector) == dimension {
					copy(matrix.data[pos*dimension:(pos+1)*dimension], vector)
					valid[pos] = true
				}
			}
			return nil
		})
	} else {
		typedIDs := make([]string, len(ids))
		for i, id := range ids {
			typedIDs[i] = typedPrefix + id
		}
		found := make([]bool, len(ids))
		_ = store.IterVectorsByIDs(typedIDs, 1024, func(batch map[string][]float32) error {
			for key, vector := range batch {
				if !strings.HasPrefix(key, typedPrefix) {
					continue
				}
				raw := strings.TrimPrefix(key, typedPrefix)
				if pos, ok := position[raw]; ok && len(vector) == dimension {
					copy(matrix.data[pos*dimension:(pos+1)*dimension], vector)
					valid[pos] = true
					found[pos] = true
				}
			}
			return nil
		})
		missing := make([]string, 0)
		for i, id := range ids {
			if !found[i] {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			_ = store.IterVectorsByIDs(missing, 1024, func(batch map[string][]float32) error {
				for key, vector := range batch {
					if pos, ok := position[key]; ok && len(vector) == dimension {
						copy(matrix.data[pos*dimension:(pos+1)*dimension], vector)
						valid[pos] = true
					}
				}
				return nil
			})
		}
	}
	l2NormalizeRows(matrix)
	return matrix, valid
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
