package storage

// A_memorix 图算法，对齐 Python graph_store.py 的 PageRank、衰减与关系哈希维护

import (
	"fmt"
	"math"
	"sort"

	"go.uber.org/zap"
)

type prCSRTransition struct {
	n       int
	indptr  []int32
	srcIdx  []int32
	weights []float32
}

func (g *GraphStore) ensurePageRankTransition() *prCSRTransition {
	n := len(g.nodes)
	if g.prTransition != nil && g.prTransitionRev == g.graphRevision && !g.adjacencyDirty && g.prTransition.n == n {
		return g.prTransition
	}
	adjacency := g.adjacency
	outDegreesInv := make([]float32, n)
	for idx := 0; idx < n; idx++ {
		if idx < adjacency.size {
			if degree := adjacency.sumRow(idx); degree != 0 {
				outDegreesInv[idx] = 1.0 / degree
			}
		}
	}
	counts := make([]int32, n)
	totalNNZ := 0
	for source := 0; source < adjacency.size; source++ {
		for _, entry := range adjacency.rows[source] {
			if int(entry.col) >= n {
				continue
			}
			counts[entry.col]++
			totalNNZ++
		}
	}
	indptr := make([]int32, n+1)
	for i := 0; i < n; i++ {
		indptr[i+1] = indptr[i] + counts[i]
	}
	srcIdx := make([]int32, totalNNZ)
	weights := make([]float32, totalNNZ)
	cursor := make([]int32, n)
	copy(cursor, indptr[:n])
	for source := 0; source < adjacency.size; source++ {
		inv := outDegreesInv[source]
		for _, entry := range adjacency.rows[source] {
			target := int(entry.col)
			if target >= n {
				continue
			}
			pos := cursor[target]
			cursor[target] = pos + 1
			srcIdx[pos] = int32(source)
			weights[pos] = entry.weight * inv
		}
	}
	g.prTransition = &prCSRTransition{
		n:       n,
		indptr:  indptr,
		srcIdx:  srcIdx,
		weights: weights,
	}
	g.prTransitionRev = g.graphRevision
	return g.prTransition
}

// ComputePageRank 计算个性化 PageRank，参数与 Python 版本一一对应
func (g *GraphStore) ComputePageRank(personalization map[string]float64, alpha float64, maxIter int, tol float64) map[string]float64 {
	if g.adjacency == nil || len(g.nodes) == 0 {
		zap.L().Warn("图为空，无法计算PageRank")
		return map[string]float64{}
	}
	n := len(g.nodes)
	tr := g.ensurePageRankTransition()

	p := make([]float64, n)
	if personalization == nil {
		uniform := 1.0 / float64(n)
		for idx := range p {
			p[idx] = uniform
		}
	} else {
		keys := make([]string, 0, len(personalization))
		for node := range personalization {
			keys = append(keys, node)
		}
		if len(keys) > 1 {
			sort.Strings(keys)
		}
		for _, node := range keys {
			canon := g.canonicalize(node)
			weight := personalization[node]
			if idx, ok := g.nodeToIdx[canon]; ok && !math.IsNaN(weight) && !math.IsInf(weight, 0) && weight > 0.0 {
				p[idx] += weight
			}
		}
		var sum float64
		for _, value := range p {
			sum += value
		}
		if sum == 0 {
			uniform := 1.0 / float64(n)
			for idx := range p {
				p[idx] = uniform
			}
		} else {
			invSum := 1.0 / sum
			for idx := range p {
				p[idx] *= invSum
			}
		}
	}
	pOrig := make([]float64, n)
	copy(pOrig, p)
	pNew := make([]float64, n)

	oneMinusAlpha := 1 - alpha
	indptr := tr.indptr
	srcIdx := tr.srcIdx
	weights := tr.weights
	converged := false
	for iteration := 0; iteration < maxIter; iteration++ {
		var currentSum float64
		for target := 0; target < n; target++ {
			var total float64
			start, end := indptr[target], indptr[target+1]
			for pos := start; pos < end; pos++ {
				total += float64(weights[pos]) * p[srcIdx[pos]]
			}
			val := alpha*total + oneMinusAlpha*pOrig[target]
			pNew[target] = val
			currentSum += val
		}
		if currentSum < 1.0 {
			diff := 1.0 - currentSum
			for idx := range pNew {
				pNew[idx] += diff * pOrig[idx]
			}
		}
		var delta float64
		for idx := range pNew {
			delta += math.Abs(pNew[idx] - p[idx])
		}
		p, pNew = pNew, p
		if delta < tol {
			zap.L().Debug("PageRank 已收敛", zap.Int("iterations", iteration+1))
			converged = true
			break
		}
	}
	if !converged {
		zap.L().Warn("PageRank 未在限定迭代次数内收敛", zap.Int("max_iter", maxIter))
	}

	result := make(map[string]float64, n)
	for idx, name := range g.nodes {
		result[name] = p[idx]
	}
	return result
}

// GetSaliencyScores 获取节点显著性得分，未脏时复用缓存
func (g *GraphStore) GetSaliencyScores() map[string]float64 {
	if g.saliencyCache != nil && !g.adjacencyDirty {
		return g.saliencyCache
	}
	zap.L().Debug("正在计算节点显著性得分")
	scores := g.ComputePageRank(nil, DefaultPageRankAlpha, DefaultPageRankMaxIter, DefaultPageRankTolerance)
	g.saliencyCache = scores
	return scores
}

// ConnectSynonyms 按相似度矩阵上三角连接同义词节点，返回新增边数量
// Python 侧在 scipy 1.18 下该实现实际会抛 TypeError，这里按文档意图实现
func (g *GraphStore) ConnectSynonyms(similarityMatrix [][]float64, nodeList []string, threshold float64) (int, error) {
	if len(similarityMatrix) != len(nodeList) {
		return 0, fmt.Errorf("节点列表长度与相似度矩阵维度不匹配: %d vs %d", len(nodeList), len(similarityMatrix))
	}
	edges := make([]Edge, 0)
	weights := make([]float64, 0)
	for i := 0; i < len(nodeList); i++ {
		for j := i + 1; j < len(similarityMatrix[i]) && j < len(nodeList); j++ {
			value := similarityMatrix[i][j]
			if value >= threshold && value < 1.0 {
				edges = append(edges, Edge{Source: nodeList[i], Target: nodeList[j]})
				weights = append(weights, value)
			}
		}
	}
	if len(edges) == 0 {
		return 0, nil
	}
	count, err := g.AddEdges(edges, weights, nil)
	if err != nil {
		return 0, err
	}
	zap.L().Info("连接相似节点完成", zap.Int("count", count), zap.Float64("threshold", threshold))
	return count, nil
}

// Decay 对全图权重乘以衰减因子，minActiveWeight 仅对齐 Python 签名
func (g *GraphStore) Decay(factor float64, minActiveWeight float64) {
	_ = minActiveWeight
	if g.adjacency == nil || factor >= 1.0 || factor <= 0.0 {
		return
	}
	graphChanged := false
	if g.adjacency.numEdges() > 0 {
		for _, entries := range g.adjacency.rows {
			for _, entry := range entries {
				if entry.weight != 0.0 {
					graphChanged = true
				}
			}
		}
	}
	factor32 := float32(factor)
	for row := range g.adjacency.rows {
		for idx := range g.adjacency.rows[row] {
			g.adjacency.rows[row][idx].weight *= factor32
		}
	}
	g.adjacencyDirty = true
	g.saliencyCache = nil
	g.prTransition = nil
	if graphChanged {
		g.recordGraphChange(false)
	}
}

// PruneRelationHashes 按 (源, 目标, 哈希) 删除关系哈希，集合清空的边会被冻结
func (g *GraphStore) PruneRelationHashes(operations []RelationHashOperation) {
	if len(operations) == 0 {
		return
	}
	removal := make([]Edge, 0, len(operations))
	removalSeen := make(map[string]struct{}, len(operations))
	for _, operation := range operations {
		srcIdx, okSrc := g.nodeToIdx[g.canonicalize(operation.Source)]
		dstIdx, okDst := g.nodeToIdx[g.canonicalize(operation.Target)]
		if !okSrc || !okDst {
			continue
		}
		key := edgeKey{src: int32(srcIdx), dst: int32(dstIdx)}
		hashes, ok := g.edgeHashMap[key]
		if !ok {
			continue
		}
		delete(hashes, operation.Hash)
		if len(hashes) != 0 {
			continue
		}
		// 只有哈希集合被清空的边才进入移除列表，对齐 Python 的 edges_to_check_removal
		g.removeEdgeHash(key)
		removalKey := operation.Source + "\x00" + operation.Target
		if _, exists := removalSeen[removalKey]; exists {
			continue
		}
		removalSeen[removalKey] = struct{}{}
		removal = append(removal, Edge{Source: operation.Source, Target: operation.Target})
	}
	g.DeactivateEdges(removal)
	g.totalEdgesDeleted += int64(len(removal))
}

// RebuildEdgeHashMap 用关系三元组重建边关系哈希映射，返回成功写入的条目数
func (g *GraphStore) RebuildEdgeHashMap(triples []RelationTriple) int {
	g.edgeHashMap = map[edgeKey]map[string]struct{}{}
	g.edgeHashOrder = nil
	count := 0
	for _, triple := range triples {
		if triple.Hash == "" {
			continue
		}
		srcIdx, okSrc := g.nodeToIdx[g.canonicalize(triple.Subject)]
		dstIdx, okDst := g.nodeToIdx[g.canonicalize(triple.Object)]
		if !okSrc || !okDst {
			continue
		}
		g.addEdgeHash(edgeKey{src: int32(srcIdx), dst: int32(dstIdx)}, triple.Hash)
		count++
	}
	g.adjacencyDirty = true
	return count
}
