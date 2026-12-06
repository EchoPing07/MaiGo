package expressionvector

import (
	"math"
	"sort"
)

// 对齐 expression_vector_index 的聚类召回常量
const (
	expressionVectorClusterPoolSize = 16
	expressionVectorCandidateLimit  = 50
	expressionVectorItemWeight      = 0.875
	expressionVectorClusterWeight   = 0.125
	expressionVectorClusterMax      = 80
)

// ExpressionVectorClusterStore 可选聚类召回能力；未实现时回退纯余弦候选
type ExpressionVectorClusterStore interface {
	ClusterScored(query []float32, filter ExpressionVectorFilter, clusterPoolSize, limit int) []ExpressionVectorHit
}

type expressionVectorClusterState struct {
	labels         map[uint]int
	clusterMembers map[int][]uint
	centers        [][]float32
	centerInvNorms []float32
	dimension      int
}

func newExpressionVectorClusterState(labels map[uint]int, centers [][]float32, dimension int) *expressionVectorClusterState {
	centerInvNorms := make([]float32, len(centers))
	for i, center := range centers {
		centerInvNorms[i] = vectorInvNorm(center)
	}
	return newExpressionVectorClusterStateWithInvNorms(labels, centers, centerInvNorms, dimension)
}

func newExpressionVectorClusterStateWithInvNorms(labels map[uint]int, centers [][]float32, centerInvNorms []float32, dimension int) *expressionVectorClusterState {
	counts := make([]int, len(centers))
	for _, clusterID := range labels {
		if clusterID >= 0 && clusterID < len(counts) {
			counts[clusterID]++
		}
	}
	clusterMembers := make(map[int][]uint, len(centers))
	for clusterID, count := range counts {
		if count > 0 {
			clusterMembers[clusterID] = make([]uint, 0, count)
		}
	}
	for id, clusterID := range labels {
		clusterMembers[clusterID] = append(clusterMembers[clusterID], id)
	}
	return &expressionVectorClusterState{
		labels:         labels,
		clusterMembers: clusterMembers,
		centers:        centers,
		centerInvNorms: centerInvNorms,
		dimension:      dimension,
	}
}

type expressionVectorClusterSample struct {
	id     uint
	vector []float32
}

// ClusterScored 对齐 expression_vector_index.select_candidates 的聚类召回与加权打分
// 先按簇中心相似度选簇，再按 item/cluster 加权分数排序，MMR 由调用方执行
func (s *InMemoryExpressionVectorStore) ClusterScored(query []float32, filter ExpressionVectorFilter, clusterPoolSize, limit int) []ExpressionVectorHit {
	if s == nil || len(query) == 0 {
		return nil
	}
	queryInvNorm := vectorInvNorm(query)
	if queryInvNorm == 0 {
		return nil
	}
	unitQuery := scaleVector(query, queryInvNorm)
	sessionFilter := newExpressionVectorSessionFilter(filter)

	s.clusterMu.Lock()
	var state *expressionVectorClusterState
	if !s.clusterDirty && s.clusterState != nil && len(s.clusterState.centers) > 0 && s.clusterState.dimension == len(unitQuery) {
		state = s.clusterState
	}
	s.clusterMu.Unlock()

	if state == nil {
		s.mu.RLock()
		allEntries := make([]expressionVectorClusterSample, 0, len(s.entries))
		for id, entry := range s.entries {
			if len(entry.vector) != len(unitQuery) {
				continue
			}
			allEntries = append(allEntries, expressionVectorClusterSample{id: id, vector: entry.vector})
		}
		s.mu.RUnlock()
		if len(allEntries) == 0 {
			return nil
		}
		state = s.clusterStateFor(allEntries)
		if state == nil || len(state.centers) == 0 {
			return nil
		}
	}

	clusterScores := make([]float32, len(state.centers))
	for index, center := range state.centers {
		if len(center) != len(unitQuery) {
			continue
		}
		invNorm := state.centerInvNorms[index]
		if invNorm == 0 {
			continue
		}
		clusterScores[index] = dotProduct(center, unitQuery) * invNorm
	}
	orderedClusters := make([]int, len(clusterScores))
	for index := range orderedClusters {
		orderedClusters[index] = index
	}
	sort.Slice(orderedClusters, func(i, j int) bool {
		left, right := clusterScores[orderedClusters[i]], clusterScores[orderedClusters[j]]
		if left != right {
			return left > right
		}
		return orderedClusters[i] < orderedClusters[j]
	})

	effectiveClusterPool := clusterPoolSize
	if effectiveClusterPool < 1 {
		effectiveClusterPool = 1
	}
	effectiveLimit := limit
	if effectiveLimit < 1 {
		effectiveLimit = 1
	}
	if effectiveLimit > expressionVectorCandidateLimit {
		effectiveLimit = expressionVectorCandidateLimit
	}

	selectedClusters := 0
	hits := make([]ExpressionVectorHit, 0, effectiveLimit)
	s.mu.RLock()
	for _, clusterID := range orderedClusters {
		memberIDs := state.clusterMembers[clusterID]
		if len(memberIDs) == 0 {
			continue
		}
		clusterScoreWeighted := clusterScores[clusterID] * expressionVectorClusterWeight
		clusterMatched := 0
		for _, id := range memberIDs {
			if !expressionVectorAllowed(id, filter) {
				continue
			}
			entry, ok := s.entries[id]
			if !ok || len(entry.vector) != len(unitQuery) {
				continue
			}
			if !sessionFilter.matches(entry.sessionID) {
				continue
			}
			clusterMatched++
			itemSimilarity := float32(0)
			if entry.invNorm != 0 {
				itemSimilarity = dotProduct(entry.vector, unitQuery) * entry.invNorm
			}
			score := itemSimilarity*expressionVectorItemWeight + clusterScoreWeighted
			hits = append(hits, ExpressionVectorHit{
				ID:      id,
				Score:   score,
				Vector:  entry.vector,
				invNorm: entry.invNorm,
			})
		}
		if clusterMatched == 0 {
			continue
		}
		selectedClusters++
		if selectedClusters >= effectiveClusterPool && len(hits) >= effectiveLimit {
			break
		}
	}
	s.mu.RUnlock()
	if len(hits) == 0 {
		return nil
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ID > hits[j].ID
	})
	return hits
}

func (s *InMemoryExpressionVectorStore) clusterStateFor(entries []expressionVectorClusterSample) *expressionVectorClusterState {
	s.clusterMu.Lock()
	defer s.clusterMu.Unlock()
	dimension := 0
	if len(entries) > 0 {
		dimension = len(entries[0].vector)
	}
	if !s.clusterDirty && s.clusterState != nil && len(s.clusterState.centers) > 0 && s.clusterState.dimension == dimension {
		var nextLabels map[uint]int
		for _, entry := range entries {
			if _, ok := s.clusterState.labels[entry.id]; ok {
				continue
			}
			if nextLabels == nil {
				nextLabels = make(map[uint]int, len(s.clusterState.labels)+4)
				for id, label := range s.clusterState.labels {
					nextLabels[id] = label
				}
			}
			nextLabels[entry.id] = selectNearestExpressionVectorCluster(entry.vector, s.clusterState.centers)
		}
		if nextLabels != nil {
			s.clusterState = newExpressionVectorClusterStateWithInvNorms(
				nextLabels,
				s.clusterState.centers,
				s.clusterState.centerInvNorms,
				s.clusterState.dimension,
			)
		}
		return s.clusterState
	}
	s.clusterState = buildExpressionVectorClusters(entries)
	s.clusterDirty = false
	return s.clusterState
}

// clusterLabels 返回当前索引条目的簇标签，持久化层写入 WebUI 聚类摘要
func (s *InMemoryExpressionVectorStore) clusterLabels() map[uint]int {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	entries := make([]expressionVectorClusterSample, 0, len(s.entries))
	for id, entry := range s.entries {
		if len(entry.vector) == 0 {
			continue
		}
		entries = append(entries, expressionVectorClusterSample{id: id, vector: entry.vector})
	}
	s.mu.RUnlock()
	state := s.clusterStateFor(entries)
	if state == nil {
		return nil
	}
	labels := make(map[uint]int, len(state.labels))
	for id, label := range state.labels {
		labels[id] = label
	}
	return labels
}

func (s *InMemoryExpressionVectorStore) invalidateClusters() {
	if s == nil {
		return
	}
	s.clusterMu.Lock()
	s.clusterDirty = true
	s.clusterMu.Unlock()
}

// assignClusterIncrementally 增量挂入最近簇中心，避免单条写入让热路径触发全量 k-means
func (s *InMemoryExpressionVectorStore) assignClusterIncrementally(id uint, vector []float32) {
	if s == nil || id == 0 || len(vector) == 0 {
		return
	}
	s.assignClustersIncrementally([]expressionVectorClusterSample{{id: id, vector: vector}})
}

// assignClustersIncrementally 批量增量挂入最近簇中心，仅拷贝一次标签表并按簇写时复制倒排索引
func (s *InMemoryExpressionVectorStore) assignClustersIncrementally(samples []expressionVectorClusterSample) {
	if s == nil || len(samples) == 0 {
		return
	}
	s.clusterMu.Lock()
	defer s.clusterMu.Unlock()
	if s.clusterDirty || s.clusterState == nil || len(s.clusterState.centers) == 0 {
		s.clusterDirty = true
		return
	}
	old := s.clusterState
	for _, sample := range samples {
		if sample.id == 0 || len(sample.vector) == 0 {
			continue
		}
		if len(sample.vector) != old.dimension {
			s.clusterDirty = true
			return
		}
	}
	finalClusters := make(map[uint]int, len(samples))
	for _, sample := range samples {
		if sample.id == 0 || len(sample.vector) == 0 {
			continue
		}
		finalClusters[sample.id] = selectNearestExpressionVectorCluster(sample.vector, old.centers)
	}
	if len(finalClusters) == 0 {
		return
	}
	removed := make(map[int]map[uint]struct{})
	added := make(map[int][]uint)
	changed := false
	for id, newCluster := range finalClusters {
		oldCluster, existed := old.labels[id]
		if existed && oldCluster == newCluster {
			continue
		}
		changed = true
		if existed {
			bucket := removed[oldCluster]
			if bucket == nil {
				bucket = make(map[uint]struct{})
				removed[oldCluster] = bucket
			}
			bucket[id] = struct{}{}
		}
		added[newCluster] = append(added[newCluster], id)
	}
	if !changed {
		return
	}
	nextLabels := make(map[uint]int, len(old.labels)+len(finalClusters))
	for existingID, label := range old.labels {
		nextLabels[existingID] = label
	}
	for id, newCluster := range finalClusters {
		nextLabels[id] = newCluster
	}
	nextMembers := make(map[int][]uint, len(old.clusterMembers)+len(added))
	for cid, members := range old.clusterMembers {
		rem := removed[cid]
		add := added[cid]
		if len(rem) == 0 && len(add) == 0 {
			nextMembers[cid] = members
			continue
		}
		updated := make([]uint, 0, len(members)-len(rem)+len(add))
		for _, memberID := range members {
			if _, drop := rem[memberID]; !drop {
				updated = append(updated, memberID)
			}
		}
		updated = append(updated, add...)
		if len(updated) > 0 {
			nextMembers[cid] = updated
		}
	}
	for cid, add := range added {
		if _, exists := old.clusterMembers[cid]; !exists && len(add) > 0 {
			nextMembers[cid] = add
		}
	}
	s.clusterState = &expressionVectorClusterState{
		labels:         nextLabels,
		clusterMembers: nextMembers,
		centers:        old.centers,
		centerInvNorms: old.centerInvNorms,
		dimension:      old.dimension,
	}
}

func (s *InMemoryExpressionVectorStore) removeClusterEntry(id uint) {
	if s == nil || id == 0 {
		return
	}
	s.removeClusterEntries([]uint{id})
}

func (s *InMemoryExpressionVectorStore) removeClusterEntries(ids []uint) {
	if s == nil || len(ids) == 0 {
		return
	}
	s.clusterMu.Lock()
	defer s.clusterMu.Unlock()
	if s.clusterDirty || s.clusterState == nil {
		s.clusterDirty = true
		return
	}
	old := s.clusterState
	removed := make(map[int]map[uint]struct{})
	dropIDs := make(map[uint]struct{}, len(ids))
	for _, id := range ids {
		if id == 0 {
			continue
		}
		oldCluster, ok := old.labels[id]
		if !ok {
			continue
		}
		if _, seen := dropIDs[id]; seen {
			continue
		}
		dropIDs[id] = struct{}{}
		bucket := removed[oldCluster]
		if bucket == nil {
			bucket = make(map[uint]struct{})
			removed[oldCluster] = bucket
		}
		bucket[id] = struct{}{}
	}
	if len(dropIDs) == 0 {
		return
	}
	if len(old.labels) <= len(dropIDs) {
		s.clusterState = nil
		s.clusterDirty = true
		return
	}
	nextLabels := make(map[uint]int, len(old.labels)-len(dropIDs))
	for existingID, label := range old.labels {
		if _, drop := dropIDs[existingID]; !drop {
			nextLabels[existingID] = label
		}
	}
	nextMembers := make(map[int][]uint, len(old.clusterMembers))
	for cid, members := range old.clusterMembers {
		rem := removed[cid]
		if len(rem) == 0 {
			nextMembers[cid] = members
			continue
		}
		updated := make([]uint, 0, len(members)-len(rem))
		for _, memberID := range members {
			if _, drop := rem[memberID]; !drop {
				updated = append(updated, memberID)
			}
		}
		if len(updated) > 0 {
			nextMembers[cid] = updated
		}
	}
	s.clusterState = &expressionVectorClusterState{
		labels:         nextLabels,
		clusterMembers: nextMembers,
		centers:        old.centers,
		centerInvNorms: old.centerInvNorms,
		dimension:      old.dimension,
	}
}

// buildExpressionVectorClusters 在归一化向量上执行确定性 cosine k-means
func buildExpressionVectorClusters(entries []expressionVectorClusterSample) *expressionVectorClusterState {
	if len(entries) == 0 {
		return nil
	}
	// embedding 后端切换会产生不同维度的向量，聚类只使用首个维度，避免点积越界
	dimension := len(entries[0].vector)
	filtered := make([]expressionVectorClusterSample, 0, len(entries))
	for _, entry := range entries {
		if len(entry.vector) == dimension {
			filtered = append(filtered, entry)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	entries = filtered
	rows := len(entries)
	flat := make([]float32, rows*dimension)
	for index, entry := range entries {
		norm := pythonRowL2Norm(entry.vector)
		normalizeRowInto(flat[index*dimension:(index+1)*dimension], entry.vector, norm)
	}
	clusterCount := chooseExpressionVectorClusterCount(rows, 0)
	centers := initializeClusterCentersNormalized(flat, rows, dimension, clusterCount)
	labels := make([]int, rows)
	nextLabels := make([]int, rows)
	for iteration := 0; iteration < 100; iteration++ {
		assignClusterLabelsNormalized(flat, rows, dimension, centers, nextLabels)
		repairEmptyClusterLabelsNormalized(nextLabels, flat, rows, dimension, centers)
		nextCenters := buildClusterCentersNormalized(flat, rows, dimension, nextLabels, centers)
		converged := true
		for index := range labels {
			if labels[index] != nextLabels[index] {
				converged = false
				break
			}
		}
		labels, nextLabels = nextLabels, labels
		centers = nextCenters
		if converged {
			break
		}
	}
	labelsMap := make(map[uint]int, rows)
	for index, entry := range entries {
		labelsMap[entry.id] = labels[index]
	}
	return newExpressionVectorClusterState(labelsMap, centers, dimension)
}

func normalizeVectorsFlat(vectors [][]float32, norms []float32, dim int) []float32 {
	rows := len(vectors)
	flat := make([]float32, rows*dim)
	for index, vector := range vectors {
		normalizeRowInto(flat[index*dim:(index+1)*dim], vector, norms[index])
	}
	return flat
}

// initializeClusterCenters 对齐 Python _run_kmeans 的 k-means++ 初始化
// 使用 numpy PCG64 seed 20260621，首中心 rng.integers(n)，后续按距离概率 rng.choice
func initializeClusterCenters(vectors [][]float32, norms []float32, clusterCount int) [][]float32 {
	if len(vectors) == 0 || clusterCount <= 0 {
		return nil
	}
	dim := len(vectors[0])
	flat := normalizeVectorsFlat(vectors, norms, dim)
	return initializeClusterCentersNormalized(flat, len(vectors), dim, clusterCount)
}

func initializeClusterCentersNormalized(flat []float32, rows, dim, clusterCount int) [][]float32 {
	indices := initializeClusterCenterIndicesNormalized(flat, rows, dim, clusterCount)
	centers := make([][]float32, 0, len(indices))
	for _, index := range indices {
		start := index * dim
		center := make([]float32, dim)
		copy(center, flat[start:start+dim])
		centers = append(centers, center)
	}
	return centers
}

func initializeClusterCenterIndicesNormalized(flat []float32, rows, dim, clusterCount int) []int {
	if rows == 0 || clusterCount <= 0 {
		return nil
	}
	if clusterCount > rows {
		clusterCount = rows
	}
	if clusterCount <= 1 {
		return []int{0}
	}
	rng := newExpressionVectorPCG64(20260621)
	first := int(rng.bounded32(uint32(rows - 1)))
	indices := make([]int, 0, clusterCount)
	indices = append(indices, first)
	center := flat[first*dim : (first+1)*dim]
	closestDistances := make([]float32, rows)
	for index := 0; index < rows; index++ {
		row := flat[index*dim : (index+1)*dim]
		closestDistances[index] = max(1-dotProduct(row, center), 0)
	}
	closestDistances[first] = 0
	selected := make([]bool, rows)
	selected[first] = true
	probabilities := make([]float32, rows)
	cdf := make([]float32, rows)
	for len(indices) < clusterCount {
		totalDistance := float32(0)
		for _, distance := range closestDistances {
			totalDistance += distance
		}
		var nextIndex int
		if totalDistance <= 0 {
			nextIndex = firstUnselectedVector(selected)
		} else {
			for index, distance := range closestDistances {
				probabilities[index] = distance / totalDistance
			}
			nextIndex = expressionVectorChoiceInto(rng, probabilities, cdf)
			if selected[nextIndex] {
				nextIndex = firstUnselectedVector(selected)
			}
		}
		indices = append(indices, nextIndex)
		selected[nextIndex] = true
		center = flat[nextIndex*dim : (nextIndex+1)*dim]
		for index := 0; index < rows; index++ {
			if selected[index] {
				closestDistances[index] = 0
				continue
			}
			row := flat[index*dim : (index+1)*dim]
			distance := max(1-dotProduct(row, center), 0)
			if distance < closestDistances[index] {
				closestDistances[index] = distance
			}
		}
	}
	return indices
}

func firstUnselectedVector(selected []bool) int {
	for index, value := range selected {
		if !value {
			return index
		}
	}
	return 0
}

// expressionVectorChoiceInto 对齐 numpy rng.choice(n, p=probabilities)
// cdf 按 float32 顺序累加并归一化，u 为 float64
func expressionVectorChoiceInto(rng *expressionVectorPCG64, probabilities, cdf []float32) int {
	var sum float32
	for index, probability := range probabilities {
		sum += probability
		cdf[index] = sum
	}
	last := cdf[len(cdf)-1]
	for index := range cdf {
		cdf[index] /= last
	}
	u := rng.random()
	for index, value := range cdf {
		if u < float64(value) {
			return index
		}
	}
	return len(cdf) - 1
}

func assignClusterLabels(vectors [][]float32, norms []float32, centers [][]float32) []int {
	labels := make([]int, len(vectors))
	if len(vectors) == 0 {
		return labels
	}
	rowBuf := make([]float32, len(vectors[0]))
	for index, vector := range vectors {
		norm := norms[index]
		row := vector
		if norm != 0 && norm != 1 {
			normalizeRowInto(rowBuf, vector, norm)
			row = rowBuf
		}
		bestCluster := 0
		bestScore := float32(math.Inf(-1))
		for clusterID, center := range centers {
			score := dotProduct(row, center)
			if score > bestScore {
				bestScore = score
				bestCluster = clusterID
			}
		}
		labels[index] = bestCluster
	}
	return labels
}

func assignClusterLabelsNormalized(flat []float32, rows, dim int, centers [][]float32, dst []int) {
	for index := 0; index < rows; index++ {
		row := flat[index*dim : (index+1)*dim]
		bestCluster := 0
		bestScore := float32(math.Inf(-1))
		for clusterID, center := range centers {
			score := dotProduct(row, center)
			if score > bestScore {
				bestScore = score
				bestCluster = clusterID
			}
		}
		dst[index] = bestCluster
	}
}

func repairEmptyClusterLabels(labels []int, vectors [][]float32, norms []float32, centers [][]float32) {
	counts := make([]int, len(centers))
	for _, label := range labels {
		if label >= 0 && label < len(counts) {
			counts[label]++
		}
	}
	for clusterID := range centers {
		if counts[clusterID] > 0 {
			continue
		}
		donorIndex := -1
		donorScore := float32(math.Inf(1))
		for index, label := range labels {
			if counts[label] <= 1 {
				continue
			}
			score := dotProductNormalizedRow(vectors[index], norms[index], centers[label])
			if score < donorScore {
				donorScore = score
				donorIndex = index
			}
		}
		if donorIndex < 0 {
			continue
		}
		counts[labels[donorIndex]]--
		labels[donorIndex] = clusterID
		counts[clusterID]++
	}
}

func repairEmptyClusterLabelsNormalized(labels []int, flat []float32, rows, dim int, centers [][]float32) {
	counts := make([]int, len(centers))
	for _, label := range labels {
		if label >= 0 && label < len(counts) {
			counts[label]++
		}
	}
	for clusterID := range centers {
		if counts[clusterID] > 0 {
			continue
		}
		donorIndex := -1
		donorScore := float32(math.Inf(1))
		for index := 0; index < rows; index++ {
			label := labels[index]
			if counts[label] <= 1 {
				continue
			}
			score := dotProduct(flat[index*dim:(index+1)*dim], centers[label])
			if score < donorScore {
				donorScore = score
				donorIndex = index
			}
		}
		if donorIndex < 0 {
			continue
		}
		counts[labels[donorIndex]]--
		labels[donorIndex] = clusterID
		counts[clusterID]++
	}
}

func buildClusterCenters(vectors [][]float32, norms []float32, labels []int, previous [][]float32) [][]float32 {
	clusterCount := len(previous)
	centers := make([][]float32, clusterCount)
	if len(vectors) == 0 {
		for clusterID := range centers {
			centers[clusterID] = append([]float32(nil), previous[clusterID]...)
		}
		return centers
	}
	members := make([]int, clusterCount)
	dim := len(vectors[0])
	for index, label := range labels {
		if label < 0 || label >= clusterCount {
			continue
		}
		center := centers[label]
		if center == nil {
			center = make([]float32, dim)
			centers[label] = center
		}
		members[label]++
		norm := norms[index]
		if norm != 0 && norm != 1 {
			for dimension, value := range vectors[index] {
				center[dimension] += value / norm
			}
		} else {
			for dimension, value := range vectors[index] {
				center[dimension] += value
			}
		}
	}
	for clusterID := range centers {
		if members[clusterID] == 0 {
			centers[clusterID] = append([]float32(nil), previous[clusterID]...)
			continue
		}
		center := centers[clusterID]
		invCount := float32(members[clusterID])
		for dimension := range center {
			center[dimension] /= invCount
		}
		if norm := pythonCenterL2Norm(center); norm != 0 {
			for dimension, value := range center {
				center[dimension] = value / norm
			}
		}
	}
	return centers
}

func buildClusterCentersNormalized(flat []float32, rows, dim int, labels []int, previous [][]float32) [][]float32 {
	clusterCount := len(previous)
	centers := make([][]float32, clusterCount)
	members := make([]int, clusterCount)
	for index := 0; index < rows; index++ {
		label := labels[index]
		if label < 0 || label >= clusterCount {
			continue
		}
		center := centers[label]
		if center == nil {
			center = make([]float32, dim)
			centers[label] = center
		}
		members[label]++
		row := flat[index*dim : (index+1)*dim]
		for dimension, value := range row {
			center[dimension] += value
		}
	}
	for clusterID := range centers {
		if members[clusterID] == 0 {
			centers[clusterID] = append([]float32(nil), previous[clusterID]...)
			continue
		}
		center := centers[clusterID]
		count := float32(members[clusterID])
		for dimension := range center {
			center[dimension] /= count
		}
		if norm := pythonCenterL2Norm(center); norm != 0 {
			for dimension, value := range center {
				center[dimension] = value / norm
			}
		}
	}
	return centers
}

func dotProductNormalizedRow(row []float32, norm float32, unit []float32) float32 {
	if norm == 0 || norm == 1 {
		return dotProduct(row, unit)
	}
	var sum float32
	for i := range row {
		sum += (row[i] / norm) * unit[i]
	}
	return sum
}

func normalizeRowInto(dst, row []float32, norm float32) {
	if norm == 0 || norm == 1 {
		copy(dst, row)
		return
	}
	for i, value := range row {
		dst[i] = value / norm
	}
}

func normalizeVectorWithNorm(vector []float32, norm float32) []float32 {
	out := make([]float32, len(vector))
	normalizeRowInto(out, vector, norm)
	return out
}

// normalizeVectorForClustering 对齐 Python l2_normalize 的逐行 float32 范数
// numpy 对 axis=1 的范数使用 float32 顺序平方和，不同于 BLAS 单向量 sdot
func normalizeVectorForClustering(vector []float32) []float32 {
	norm := pythonRowL2Norm(vector)
	if norm == 0 {
		return append([]float32(nil), vector...)
	}
	out := make([]float32, len(vector))
	for index, value := range vector {
		out[index] = value / norm
	}
	return out
}

// normalizeVectorCenter 对齐 Python _build_cluster_centers_from_labels 的单向量范数
// np.linalg.norm 对 1D float32 走 BLAS sdot，乘积为 float32、累加为 float64
func normalizeVectorCenter(vector []float32) []float32 {
	norm := pythonCenterL2Norm(vector)
	if norm == 0 {
		return append([]float32(nil), vector...)
	}
	out := make([]float32, len(vector))
	for index, value := range vector {
		out[index] = value / norm
	}
	return out
}

func pythonRowL2Norm(vector []float32) float32 {
	var sum float32
	for _, value := range vector {
		sum += value * value
	}
	return float32(math.Sqrt(float64(sum)))
}

func pythonCenterL2Norm(vector []float32) float32 {
	var sum float64
	for _, value := range vector {
		sum += float64(value * value)
	}
	return float32(math.Sqrt(float64(float32(sum))))
}

var _ ExpressionVectorClusterStore = (*InMemoryExpressionVectorStore)(nil)
