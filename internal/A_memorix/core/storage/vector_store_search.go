package storage

// A_memorix 向量写入、批量检索与顺序流式读取
// 对齐 Python 的 add / _flush_write_buffer / search / get_vectors / iter_vectors_by_ids / warmup_index

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
)

const (
	invNormUncomputed       uint32 = 0xFFFFFFFF
	scanChunkBytes                 = 256 * 1024
	indexedSearchMaxAllowed        = 4096
)

type scanChunkBuffer struct {
	floats []float32
	rawF16 []byte
}

var scanBufferPool = sync.Pool{
	New: func() any { return &scanChunkBuffer{} },
}

func borrowScanBuffer(floatCap int, rawF16Cap int) *scanChunkBuffer {
	buf := scanBufferPool.Get().(*scanChunkBuffer)
	if cap(buf.floats) < floatCap {
		buf.floats = make([]float32, floatCap)
	} else {
		buf.floats = buf.floats[:floatCap]
	}
	if rawF16Cap > 0 {
		if cap(buf.rawF16) < rawF16Cap {
			buf.rawF16 = make([]byte, rawF16Cap)
		} else {
			buf.rawF16 = buf.rawF16[:rawF16Cap]
		}
	}
	return buf
}

func returnScanBuffer(buf *scanChunkBuffer) {
	if buf != nil {
		scanBufferPool.Put(buf)
	}
}

// Add 写入向量，对齐 VectorStore.add 的校验顺序与返回值
// 向量必须已归一化前的原始值，内部会做 L2 归一化后写入
func (s *VectorStore) Add(vectors [][]float32, ids []string) (int, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.addLocked(vectors, ids)
}

// addLocked 是 Add 的持锁实现，供旧格式迁移复用
func (s *VectorStore) addLocked(vectors [][]float32, ids []string) (int, error) {
	if err := s.raiseIfCleanupCheckpointBrokenLocked(); err != nil {
		return 0, err
	}
	if err := validateVectorBatch(vectors, ids, s.dimension); err != nil {
		return 0, err
	}

	normalized := make([][]float32, len(vectors))
	for index, vector := range vectors {
		row := append([]float32(nil), vector...)
		normalizeVector(row)
		normalized[index] = row
	}

	tombstoned := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, known := s.knownHashes[id]; !known {
			continue
		}
		if _, deleted := s.deletedIDs[s.generateID(id)]; deleted {
			tombstoned = append(tombstoned, id)
		}
	}
	if len(tombstoned) != 0 {
		return 0, fmt.Errorf("%d 个向量 ID 已被删除，请先调用 restore() 恢复", len(tombstoned))
	}

	pendingVectors := make([][]float32, 0, len(ids))
	pendingIDs := make([]int64, 0, len(ids))
	pendingHashes := make([]string, 0, len(ids))
	for index, id := range ids {
		if _, known := s.knownHashes[id]; known {
			continue
		}
		pendingVectors = append(pendingVectors, normalized[index])
		pendingIDs = append(pendingIDs, s.generateID(id))
		pendingHashes = append(pendingHashes, id)
	}
	if len(pendingHashes) == 0 {
		return 0, nil
	}

	s.writeBufferVecs = append(s.writeBufferVecs, pendingVectors...)
	s.writeBufferIDs = append(s.writeBufferIDs, pendingIDs...)
	for _, hashValue := range pendingHashes {
		s.knownHashes[hashValue] = struct{}{}
	}
	s.invalidateIDMap()

	if len(s.writeBufferIDs) >= s.bufferSize {
		if err := s.flushWriteBufferLocked(); err != nil {
			return 0, err
		}
	}

	if !s.trained {
		// 未训练阶段由 flush 统一写入回退索引，这里只更新储水池
		s.updateReservoirLocked(pendingVectors)
		if len(s.reservoir) >= VectorTrainSize {
			zap.L().Info("训练样本达到上限，开始训练...")
			s.trainAndReplayLocked()
		}
	}

	s.totalAdded += len(pendingIDs)
	return len(pendingIDs), nil
}

// validateVectorBatch 按 Python add 的顺序校验形状、ID、有限性与范数
func validateVectorBatch(vectors [][]float32, ids []string, dimension int) error {
	if len(vectors) == 0 {
		return fmt.Errorf("vectors must have shape (N, D), got (0,)")
	}
	width := len(vectors[0])
	for _, vector := range vectors {
		if len(vector) != width {
			return fmt.Errorf("vectors must have shape (N, D), got (%d,)", len(vectors))
		}
	}
	if len(vectors) != len(ids) {
		return fmt.Errorf("Vector/ID count mismatch: %d vs %d", len(vectors), len(ids))
	}
	if width != dimension {
		return fmt.Errorf("Dimension mismatch: %d vs %d", width, dimension)
	}
	for _, id := range ids {
		if id == "" {
			return fmt.Errorf("Vector IDs must be non-empty strings")
		}
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, duplicate := seen[id]; duplicate {
			return fmt.Errorf("Vector IDs must be unique within one add batch")
		}
		seen[id] = struct{}{}
	}
	for _, vector := range vectors {
		for _, value := range vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return fmt.Errorf("vectors contain non-finite values")
			}
		}
	}
	for _, vector := range vectors {
		if vectorNormValue(vector) <= 1e-12 {
			return fmt.Errorf("vectors contain zero-norm rows")
		}
	}
	return nil
}

// decodeBigEndianInt64 把大端 8 字节解释为 int64
func decodeBigEndianInt64(raw []byte) int64 {
	var value uint64
	for index := 0; index < 8; index++ {
		value = value<<8 | uint64(raw[index])
	}
	return int64(value)
}

func (s *VectorStore) ensureScanSnapshotLocked() *vectorScanSnapshot {
	if s.scanSnap != nil {
		return s.scanSnap
	}
	idToStr := s.intToStrMapLocked()
	rowSize := int(s.vectorItemSizeLocked())
	rows := make([]vectorScanRow, 0, len(s.entries))
	seen := make(map[int64]struct{}, len(s.entries))
	hasDeleted := false
	var seq int32
	for _, intID := range s.entryOrder {
		if _, dup := seen[intID]; dup {
			continue
		}
		entry, ok := s.entries[intID]
		if !ok {
			continue
		}
		seen[intID] = struct{}{}
		hashValue, ok := idToStr[intID]
		if !ok {
			continue
		}
		_, deleted := s.deletedIDs[intID]
		if deleted {
			hasDeleted = true
		}
		rows = append(rows, vectorScanRow{
			intID:       intID,
			hash:        hashValue,
			offset:      entry.offset,
			seq:         seq,
			deleted:     deleted,
			unquantized: entry.unquantized,
		})
		seq++
	}
	// 按物理磁盘偏移升序排列，最大化顺序读命中率；seq 保留原始稳定并列顺序
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].offset != rows[j].offset {
			return rows[i].offset < rows[j].offset
		}
		return rows[i].seq < rows[j].seq
	})
	invNormBits := make([]uint32, len(rows))
	oneBits := math.Float32bits(1.0)
	for i := range rows {
		entry := s.entries[rows[i].intID]
		if rows[i].unquantized != nil || !entry.normalize {
			invNormBits[i] = oneBits
		} else {
			invNormBits[i] = invNormUncomputed
		}
	}
	snap := &vectorScanSnapshot{
		rows:        rows,
		invNormBits: invNormBits,
		hasDeleted:  hasDeleted,
		rowSize:     rowSize,
		dimension:   s.dimension,
		binSize:     int64(s.binCount) * int64(rowSize),
		vectorDtype: s.vectorDtype,
	}
	s.scanSnap = snap
	return snap
}

func (s *VectorStore) ensureReadFileLocked(requiredBytes int64) (*os.File, []byte, error) {
	path := s.binPath()
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	if s.readFile == nil || s.readFilePath != path {
		if s.readMapping != nil {
			_ = s.readMapping.Close()
			s.readMapping = nil
			s.mappedSize = 0
		}
		if s.readFile != nil {
			_ = s.readFile.Close()
			s.readFile = nil
			s.readFilePath = ""
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, nil, err
		}
		s.readFile = file
		s.readFilePath = path
	}
	if requiredBytes > 0 && (s.readMapping == nil || s.mappedSize < requiredBytes) {
		if s.readMapping != nil {
			_ = s.readMapping.Close()
			s.readMapping = nil
			s.mappedSize = 0
		}
		if mapping, err := mapFileReadOnly(s.readFile, requiredBytes); err == nil && mapping != nil {
			s.readMapping = mapping
			s.mappedSize = requiredBytes
		}
	}
	return s.readFile, s.readMapping.Bytes(), nil
}

type searchCandidate struct {
	seq   int32
	hash  string
	score float64
}

func candidateBetter(a, b searchCandidate) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	return a.seq < b.seq
}

// topKMinHeap 维护长度不超过 k 的最小堆，堆顶为当前 Top-K 中最弱元素
type topKMinHeap struct {
	k     int
	items []searchCandidate
}

func newTopKMinHeap(k int) topKMinHeap {
	return topKMinHeap{k: k, items: make([]searchCandidate, 0, k)}
}

func (h *topKMinHeap) push(seq int32, hash string, score float64) {
	if len(h.items) < h.k {
		h.items = append(h.items, searchCandidate{seq: seq, hash: hash, score: score})
		h.siftUp(len(h.items) - 1)
		return
	}
	worst := h.items[0]
	if score < worst.score || (score == worst.score && seq >= worst.seq) {
		return
	}
	h.items[0] = searchCandidate{seq: seq, hash: hash, score: score}
	h.siftDown(0)
}

func (h *topKMinHeap) siftUp(idx int) {
	for idx > 0 {
		parent := (idx - 1) / 2
		if candidateBetter(h.items[parent], h.items[idx]) {
			h.items[parent], h.items[idx] = h.items[idx], h.items[parent]
			idx = parent
		} else {
			break
		}
	}
}

func (h *topKMinHeap) siftDown(idx int) {
	n := len(h.items)
	for {
		left := idx*2 + 1
		if left >= n {
			break
		}
		worst := left
		right := left + 1
		if right < n && candidateBetter(h.items[left], h.items[right]) {
			worst = right
		}
		if candidateBetter(h.items[idx], h.items[worst]) {
			h.items[idx], h.items[worst] = h.items[worst], h.items[idx]
			idx = worst
		} else {
			break
		}
	}
}

type searchWorkspace struct {
	heaps   []topKMinHeap
	backing []searchCandidate
	merged  []searchCandidate
}

var searchWorkspacePool = sync.Pool{
	New: func() any { return &searchWorkspace{} },
}

func borrowSearchWorkspace(workers, numQueries, k int) *searchWorkspace {
	ws := searchWorkspacePool.Get().(*searchWorkspace)
	totalHeaps := workers * numQueries
	if cap(ws.heaps) < totalHeaps {
		ws.heaps = make([]topKMinHeap, totalHeaps)
	} else {
		ws.heaps = ws.heaps[:totalHeaps]
	}
	totalCap := totalHeaps * k
	if cap(ws.backing) < totalCap {
		ws.backing = make([]searchCandidate, totalCap)
	} else {
		ws.backing = ws.backing[:totalCap]
	}
	for i := 0; i < totalHeaps; i++ {
		ws.heaps[i] = topKMinHeap{
			k:     k,
			items: ws.backing[i*k : i*k : (i+1)*k],
		}
	}
	if cap(ws.merged) < workers*k {
		ws.merged = make([]searchCandidate, 0, workers*k)
	} else {
		ws.merged = ws.merged[:0]
	}
	return ws
}

func returnSearchWorkspace(ws *searchWorkspace) {
	if ws != nil {
		// 清理字符串引用，避免长期持有旧哈希字符串
		clear(ws.backing)
		clear(ws.merged[:cap(ws.merged)])
		searchWorkspacePool.Put(ws)
	}
}

func finalizeTopKInto(heaps []topKMinHeap, k int, mergedBuf []searchCandidate) ([]string, []float64) {
	merged := mergedBuf[:0]
	for i := range heaps {
		merged = append(merged, heaps[i].items...)
	}
	if len(merged) == 0 {
		return []string{}, []float64{}
	}
	sort.Slice(merged, func(i, j int) bool {
		return candidateBetter(merged[i], merged[j])
	})
	if len(merged) > k {
		merged = merged[:k]
	}
	ids := make([]string, len(merged))
	scores := make([]float64, len(merged))
	for i, item := range merged {
		ids[i] = item.hash
		scores[i] = item.score
	}
	return ids, scores
}

func validateAndNormalizeQuery(query []float32, dimension int) ([]float32, error) {
	if len(query) != dimension {
		if len(query) == 0 {
			return nil, fmt.Errorf("query embedding must have shape (D,) or (1, D), got (0,)")
		}
		return nil, fmt.Errorf("query embedding dimension mismatch: expected=%d got=%d", dimension, len(query))
	}
	for _, value := range query {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, fmt.Errorf("query embedding contains non-finite values")
		}
	}
	queryLocal := append([]float32(nil), query...)
	normalizeVector(queryLocal)
	return queryLocal, nil
}

// Search 检索向量，对齐 VectorStore.search
// 返回按分数降序排列的字符串 ID 与内积分数（L2 归一化后即余弦相似度）
func (s *VectorStore) Search(query []float32, k int, filterDeleted bool, allowedIDs []string) ([]string, []float64, error) {
	idsBatch, scoresBatch, err := s.SearchBatch([][]float32{query}, k, filterDeleted, allowedIDs)
	if err != nil {
		return nil, nil, err
	}
	return idsBatch[0], scoresBatch[0], nil
}

// SearchBatch 在单次磁盘扫描中批量检索多条查询向量，结果与逐条调用 Search 一致
func (s *VectorStore) SearchBatch(queries [][]float32, k int, filterDeleted bool, allowedIDs []string) ([][]string, [][]float64, error) {
	numQueries := len(queries)
	if numQueries == 0 {
		return [][]string{}, [][]float64{}, nil
	}
	normQueries := make([][]float32, numQueries)
	for i, query := range queries {
		normed, err := validateAndNormalizeQuery(query, s.dimension)
		if err != nil {
			return nil, nil, err
		}
		normQueries[i] = normed
	}

	if allowedIDs != nil && len(allowedIDs) == 0 {
		return emptyBatchResult(numQueries), emptyBatchScores(numQueries), nil
	}

	s.lock.Lock()
	if err := s.raiseIfCleanupCheckpointBrokenLocked(); err != nil {
		s.lock.Unlock()
		return nil, nil, err
	}
	if err := s.flushWriteBufferLocked(); err != nil {
		s.lock.Unlock()
		return nil, nil, err
	}
	if len(s.entries) == 0 {
		s.lock.Unlock()
		return emptyBatchResult(numQueries), emptyBatchScores(numQueries), nil
	}
	snap := s.ensureScanSnapshotLocked()
	if len(snap.rows) == 0 {
		s.lock.Unlock()
		return emptyBatchResult(numQueries), emptyBatchScores(numQueries), nil
	}
	checkDeleted := filterDeleted && snap.hasDeleted
	var indexedRows []int
	useIndexed := allowedIDs != nil && len(allowedIDs) <= indexedSearchMaxAllowed && len(allowedIDs)*8 < len(snap.rows)
	if useIndexed {
		indexedRows = s.resolveAllowedSnapshotRowsLocked(snap, allowedIDs, checkDeleted)
		if len(indexedRows) == 0 {
			s.lock.Unlock()
			return emptyBatchResult(numQueries), emptyBatchScores(numQueries), nil
		}
	}
	file, mapped, err := s.ensureReadFileLocked(snap.binSize)
	if err != nil {
		s.lock.Unlock()
		return nil, nil, err
	}
	// 在释放 s.lock 前获取 ioMu.RLock，保证并发读安全且避免 Windows 文件替换冲突
	s.ioMu.RLock()
	s.lock.Unlock()
	defer s.ioMu.RUnlock()

	requestedK := max(1, k)
	if useIndexed {
		return scanSnapshotIndexedBatch(snap, file, mapped, indexedRows, normQueries, requestedK)
	}
	var allowed map[string]struct{}
	if allowedIDs != nil {
		allowed = make(map[string]struct{}, len(allowedIDs))
		for _, value := range allowedIDs {
			allowed[value] = struct{}{}
		}
	}
	return scanSnapshotBatch(snap, file, mapped, normQueries, requestedK, checkDeleted, allowed)
}

func (s *VectorStore) resolveAllowedSnapshotRowsLocked(snap *vectorScanSnapshot, allowedIDs []string, checkDeleted bool) []int {
	rows := snap.rows
	indices := make([]int, 0, len(allowedIDs))
	for _, hashValue := range allowedIDs {
		if _, known := s.knownHashes[hashValue]; !known {
			continue
		}
		intID := s.generateID(hashValue)
		entry, ok := s.entries[intID]
		if !ok {
			continue
		}
		idx, found := findSnapshotRowIndex(rows, entry.offset, intID, hashValue)
		if !found {
			continue
		}
		if checkDeleted && rows[idx].deleted {
			continue
		}
		indices = append(indices, idx)
	}
	return indices
}

func findSnapshotRowIndex(rows []vectorScanRow, offset int64, intID int64, hash string) (int, bool) {
	idx := sort.Search(len(rows), func(i int) bool {
		return rows[i].offset >= offset
	})
	for ; idx < len(rows) && rows[idx].offset == offset; idx++ {
		if rows[idx].intID == intID && rows[idx].hash == hash {
			return idx, true
		}
	}
	return -1, false
}

func scanSnapshotIndexedBatch(
	snap *vectorScanSnapshot,
	file *os.File,
	mapped []byte,
	rowIndices []int,
	queries [][]float32,
	k int,
) ([][]string, [][]float64, error) {
	if len(rowIndices) > 1 {
		sort.Ints(rowIndices)
		uniqueCount := 1
		for i := 1; i < len(rowIndices); i++ {
			if rowIndices[i] != rowIndices[uniqueCount-1] {
				rowIndices[uniqueCount] = rowIndices[i]
				uniqueCount++
			}
		}
		rowIndices = rowIndices[:uniqueCount]
	}
	numTargets := len(rowIndices)
	numQueries := len(queries)

	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 || numTargets < 512 {
		workers = 1
	}

	ws := borrowSearchWorkspace(workers, numQueries, k)
	defer returnSearchWorkspace(ws)

	useZeroCopyF32 := snap.vectorDtype != VectorDtypeFloat16 && isLittleEndianHost
	fullMapped := int64(len(mapped)) >= snap.binSize && snap.binSize > 0

	scanSlice := func(workerIdx, start, end int) error {
		heaps := ws.heaps[workerIdx*numQueries : (workerIdx+1)*numQueries]
		dim := snap.dimension
		rowSize := snap.rowSize

		var buf *scanChunkBuffer
		var rawRead []byte
		if !(fullMapped && useZeroCopyF32) {
			if fullMapped {
				buf = borrowScanBuffer(dim, 0)
			} else if useZeroCopyF32 {
				buf = borrowScanBuffer(dim, 0)
				rawRead = floatsAsBytes(buf.floats)
			} else {
				buf = borrowScanBuffer(dim, rowSize)
				rawRead = buf.rawF16
			}
			defer returnScanBuffer(buf)
		}

		var batchScores [4]float32

		for pos := start; pos < end; pos++ {
			idx := rowIndices[pos]
			row := &snap.rows[idx]

			var vec []float32
			if row.unquantized != nil {
				vec = row.unquantized
			} else {
				offset := row.offset
				if fullMapped && offset+int64(rowSize) <= int64(len(mapped)) {
					raw := mapped[offset : offset+int64(rowSize)]
					if useZeroCopyF32 {
						vec = bytesAsFloats(raw)
					} else if snap.vectorDtype == VectorDtypeFloat16 {
						decodeFloat16Into(buf.floats[:dim], raw)
						vec = buf.floats[:dim]
					} else {
						decodeFloat32Into(buf.floats[:dim], raw)
						vec = buf.floats[:dim]
					}
				} else {
					if offset < 0 || offset+int64(rowSize) > snap.binSize {
						return fmt.Errorf("向量数据读取不完整: int_id=%d", row.intID)
					}
					if _, err := file.ReadAt(rawRead[:rowSize], offset); err != nil {
						return fmt.Errorf("读取向量失败: int_id=%d: %w", row.intID, err)
					}
					if useZeroCopyF32 {
						vec = buf.floats[:dim]
					} else if snap.vectorDtype == VectorDtypeFloat16 {
						decodeFloat16Into(buf.floats[:dim], rawRead[:rowSize])
						vec = buf.floats[:dim]
					} else {
						decodeFloat32Into(buf.floats[:dim], rawRead[:rowSize])
						vec = buf.floats[:dim]
					}
				}
			}

			bits := atomic.LoadUint32(&snap.invNormBits[idx])
			var invNorm float32
			if bits == invNormUncomputed {
				invNorm = computeInvNorm(vec)
				atomic.StoreUint32(&snap.invNormBits[idx], math.Float32bits(invNorm))
			} else {
				invNorm = math.Float32frombits(bits)
			}

			if numQueries == 1 {
				score := dotFloat32Fast(queries[0], vec)
				if invNorm != 1 {
					score *= invNorm
				}
				heaps[0].push(row.seq, row.hash, float64(score))
				continue
			}

			q := 0
			for ; q+3 < numQueries; q += 4 {
				dotFloat32Batch4Fast(vec, queries[q], queries[q+1], queries[q+2], queries[q+3], &batchScores)
				if invNorm != 1 {
					batchScores[0] *= invNorm
					batchScores[1] *= invNorm
					batchScores[2] *= invNorm
					batchScores[3] *= invNorm
				}
				heaps[q].push(row.seq, row.hash, float64(batchScores[0]))
				heaps[q+1].push(row.seq, row.hash, float64(batchScores[1]))
				heaps[q+2].push(row.seq, row.hash, float64(batchScores[2]))
				heaps[q+3].push(row.seq, row.hash, float64(batchScores[3]))
			}
			for ; q < numQueries; q++ {
				score := dotFloat32Fast(queries[q], vec)
				if invNorm != 1 {
					score *= invNorm
				}
				heaps[q].push(row.seq, row.hash, float64(score))
			}
		}
		return nil
	}

	if workers == 1 {
		if err := scanSlice(0, 0, numTargets); err != nil {
			return nil, nil, err
		}
	} else {
		var wg sync.WaitGroup
		errs := make([]error, workers)
		chunk := (numTargets + workers - 1) / workers
		for w := 0; w < workers; w++ {
			start := w * chunk
			if start >= numTargets {
				break
			}
			end := min(start+chunk, numTargets)
			wg.Add(1)
			go func(workerIdx, s, e int) {
				defer wg.Done()
				errs[workerIdx] = scanSlice(workerIdx, s, e)
			}(w, start, end)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return nil, nil, err
			}
		}
	}

	outIDs := make([][]string, numQueries)
	outScores := make([][]float64, numQueries)
	if workers == 1 {
		for q := 0; q < numQueries; q++ {
			outIDs[q], outScores[q] = finalizeTopKInto(ws.heaps[q:q+1], k, ws.merged)
		}
		return outIDs, outScores, nil
	}
	qHeaps := make([]topKMinHeap, workers)
	for q := 0; q < numQueries; q++ {
		for w := 0; w < workers; w++ {
			qHeaps[w] = ws.heaps[w*numQueries+q]
		}
		outIDs[q], outScores[q] = finalizeTopKInto(qHeaps, k, ws.merged)
	}
	return outIDs, outScores, nil
}

func emptyBatchResult(n int) [][]string {
	out := make([][]string, n)
	for i := range out {
		out[i] = []string{}
	}
	return out
}

func emptyBatchScores(n int) [][]float64 {
	out := make([][]float64, n)
	for i := range out {
		out[i] = []float64{}
	}
	return out
}

func scanSnapshotBatch(
	snap *vectorScanSnapshot,
	file *os.File,
	mapped []byte,
	queries [][]float32,
	k int,
	checkDeleted bool,
	allowed map[string]struct{},
) ([][]string, [][]float64, error) {
	numRows := len(snap.rows)
	numQueries := len(queries)
	rowsPerRead := max(1, scanChunkBytes/snap.rowSize)
	if allowed != nil && len(allowed) < numRows/16 {
		rowsPerRead = 1
	}

	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers < 1 || numRows < 2048 || (allowed != nil && len(allowed) < 512) {
		workers = 1
	}

	ws := borrowSearchWorkspace(workers, numQueries, k)
	defer returnSearchWorkspace(ws)

	useZeroCopyF32 := snap.vectorDtype != VectorDtypeFloat16 && isLittleEndianHost
	fullMapped := int64(len(mapped)) >= snap.binSize && snap.binSize > 0

	scanRange := func(workerIdx, start, end int) error {
		heaps := ws.heaps[workerIdx*numQueries : (workerIdx+1)*numQueries]
		dim := snap.dimension
		rowSize := snap.rowSize

		var buf *scanChunkBuffer
		var rawRead []byte
		if !(fullMapped && useZeroCopyF32) {
			if fullMapped {
				buf = borrowScanBuffer(dim, 0)
			} else if useZeroCopyF32 {
				buf = borrowScanBuffer(rowsPerRead*dim, 0)
				rawRead = floatsAsBytes(buf.floats)
			} else {
				buf = borrowScanBuffer(dim, rowsPerRead*rowSize)
				rawRead = buf.rawF16
			}
			defer returnScanBuffer(buf)
		}

		var readStart, readEnd int64
		var batchScores [4]float32

		for idx := start; idx < end; idx++ {
			row := &snap.rows[idx]
			if checkDeleted && row.deleted {
				continue
			}
			if allowed != nil {
				if _, ok := allowed[row.hash]; !ok {
					continue
				}
			}

			var vec []float32
			if row.unquantized != nil {
				vec = row.unquantized
			} else {
				offset := row.offset
				if fullMapped && offset+int64(rowSize) <= int64(len(mapped)) {
					raw := mapped[offset : offset+int64(rowSize)]
					if useZeroCopyF32 {
						vec = bytesAsFloats(raw)
					} else if snap.vectorDtype == VectorDtypeFloat16 {
						decodeFloat16Into(buf.floats[:dim], raw)
						vec = buf.floats[:dim]
					} else {
						decodeFloat32Into(buf.floats[:dim], raw)
						vec = buf.floats[:dim]
					}
				} else {
					if offset < readStart || offset+int64(rowSize) > readEnd {
						count := min(int64(len(rawRead)), snap.binSize-offset)
						if count < int64(rowSize) {
							return fmt.Errorf("向量数据读取不完整: int_id=%d", row.intID)
						}
						if _, err := file.ReadAt(rawRead[:count], offset); err != nil {
							return fmt.Errorf("读取向量失败: int_id=%d: %w", row.intID, err)
						}
						readStart, readEnd = offset, offset+count
					}
					rel := offset - readStart
					if useZeroCopyF32 {
						base := int(rel / 4)
						vec = buf.floats[base : base+dim]
					} else if snap.vectorDtype == VectorDtypeFloat16 {
						decodeFloat16Into(buf.floats[:dim], rawRead[rel:rel+int64(rowSize)])
						vec = buf.floats[:dim]
					} else {
						decodeFloat32Into(buf.floats[:dim], rawRead[rel:rel+int64(rowSize)])
						vec = buf.floats[:dim]
					}
				}
			}

			bits := atomic.LoadUint32(&snap.invNormBits[idx])
			var invNorm float32
			if bits == invNormUncomputed {
				invNorm = computeInvNorm(vec)
				atomic.StoreUint32(&snap.invNormBits[idx], math.Float32bits(invNorm))
			} else {
				invNorm = math.Float32frombits(bits)
			}

			if numQueries == 1 {
				score := dotFloat32Fast(queries[0], vec)
				if invNorm != 1 {
					score *= invNorm
				}
				heaps[0].push(row.seq, row.hash, float64(score))
				continue
			}

			q := 0
			for ; q+3 < numQueries; q += 4 {
				dotFloat32Batch4Fast(vec, queries[q], queries[q+1], queries[q+2], queries[q+3], &batchScores)
				if invNorm != 1 {
					batchScores[0] *= invNorm
					batchScores[1] *= invNorm
					batchScores[2] *= invNorm
					batchScores[3] *= invNorm
				}
				heaps[q].push(row.seq, row.hash, float64(batchScores[0]))
				heaps[q+1].push(row.seq, row.hash, float64(batchScores[1]))
				heaps[q+2].push(row.seq, row.hash, float64(batchScores[2]))
				heaps[q+3].push(row.seq, row.hash, float64(batchScores[3]))
			}
			for ; q < numQueries; q++ {
				score := dotFloat32Fast(queries[q], vec)
				if invNorm != 1 {
					score *= invNorm
				}
				heaps[q].push(row.seq, row.hash, float64(score))
			}
		}
		return nil
	}

	if workers == 1 {
		if err := scanRange(0, 0, numRows); err != nil {
			return nil, nil, err
		}
	} else {
		var wg sync.WaitGroup
		errs := make([]error, workers)
		chunk := (numRows + workers - 1) / workers
		for w := 0; w < workers; w++ {
			start := w * chunk
			if start >= numRows {
				break
			}
			end := min(start+chunk, numRows)
			wg.Add(1)
			go func(workerIdx, s, e int) {
				defer wg.Done()
				errs[workerIdx] = scanRange(workerIdx, s, e)
			}(w, start, end)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return nil, nil, err
			}
		}
	}

	outIDs := make([][]string, numQueries)
	outScores := make([][]float64, numQueries)
	if workers == 1 {
		for q := 0; q < numQueries; q++ {
			outIDs[q], outScores[q] = finalizeTopKInto(ws.heaps[q:q+1], k, ws.merged)
		}
		return outIDs, outScores, nil
	}
	qHeaps := make([]topKMinHeap, workers)
	for q := 0; q < numQueries; q++ {
		for w := 0; w < workers; w++ {
			qHeaps[w] = ws.heaps[w*numQueries+q]
		}
		outIDs[q], outScores[q] = finalizeTopKInto(qHeaps, k, ws.merged)
	}
	return outIDs, outScores, nil
}

type diskRowTask struct {
	diskRow   int64
	intID     int64
	hash      string
	targetIdx int
}

// readDiskRowsSequential 按物理磁盘顺序读取指定行，优先使用只读内存映射零拷贝路径
func readDiskRowsSequential(
	file *os.File,
	mapped []byte,
	binSize int64,
	tasks []diskRowTask,
	dimension int,
	rowSize int,
	dtype string,
	onRow func(task diskRowTask, vec []float32) error,
) error {
	if len(tasks) == 0 {
		return nil
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].diskRow < tasks[j].diskRow
	})

	rowsPerRead := max(1, scanChunkBytes/rowSize)
	useZeroCopyF32 := dtype != VectorDtypeFloat16 && isLittleEndianHost
	fullMapped := int64(len(mapped)) >= binSize && binSize > 0

	var buf *scanChunkBuffer
	var rawRead []byte
	if !(fullMapped && useZeroCopyF32) {
		if fullMapped {
			buf = borrowScanBuffer(dimension, 0)
		} else if useZeroCopyF32 {
			buf = borrowScanBuffer(rowsPerRead*dimension, 0)
			rawRead = floatsAsBytes(buf.floats)
		} else {
			buf = borrowScanBuffer(dimension, rowsPerRead*rowSize)
			rawRead = buf.rawF16
		}
		defer returnScanBuffer(buf)
	}

	var readStart, readEnd int64
	for _, task := range tasks {
		offset := task.diskRow * int64(rowSize)
		var vec []float32
		if fullMapped && offset+int64(rowSize) <= int64(len(mapped)) {
			raw := mapped[offset : offset+int64(rowSize)]
			if useZeroCopyF32 {
				vec = bytesAsFloats(raw)
			} else if dtype == VectorDtypeFloat16 {
				decodeFloat16Into(buf.floats[:dimension], raw)
				vec = buf.floats[:dimension]
			} else {
				decodeFloat32Into(buf.floats[:dimension], raw)
				vec = buf.floats[:dimension]
			}
		} else {
			if offset < readStart || offset+int64(rowSize) > readEnd {
				count := min(int64(len(rawRead)), binSize-offset)
				if count < int64(rowSize) {
					return fmt.Errorf("向量数据读取不完整: int_id=%d", task.intID)
				}
				if _, err := file.ReadAt(rawRead[:count], offset); err != nil {
					return fmt.Errorf("向量数据读取不完整: int_id=%d", task.intID)
				}
				readStart, readEnd = offset, offset+count
			}
			rel := offset - readStart
			if useZeroCopyF32 {
				base := int(rel / 4)
				vec = buf.floats[base : base+dimension]
			} else if dtype == VectorDtypeFloat16 {
				decodeFloat16Into(buf.floats[:dimension], rawRead[rel:rel+int64(rowSize)])
				vec = buf.floats[:dimension]
			} else {
				decodeFloat32Into(buf.floats[:dimension], rawRead[rel:rel+int64(rowSize)])
				vec = buf.floats[:dimension]
			}
		}
		if err := onRow(task, vec); err != nil {
			return err
		}
	}
	return nil
}

// GetVectors 按字符串 ID 读取已持久化向量，对齐 get_vectors
func (s *VectorStore) GetVectors(ids []string) (map[string][]float32, error) {
	result := make(map[string][]float32, len(ids))
	err := s.IterVectorsByIDs(ids, 1024, func(batch map[string][]float32) error {
		for key, value := range batch {
			result[key] = value
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// IterVectorsByIDs 分批按磁盘顺序流式读取持久化向量，对齐 iter_vectors_by_ids
func (s *VectorStore) IterVectorsByIDs(ids []string, batchSize int, fn func(batch map[string][]float32) error) error {
	s.lock.Lock()
	if err := s.raiseIfCleanupCheckpointBrokenLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	requested := make([]string, 0, len(ids))
	for _, item := range ids {
		trimmed := strings.TrimFunc(item, pyIsSpace)
		if trimmed != "" {
			requested = append(requested, trimmed)
		}
	}
	if len(requested) == 0 {
		s.lock.Unlock()
		return nil
	}
	safeBatchSize := batchSize
	if safeBatchSize <= 0 {
		safeBatchSize = 1024
	}
	if err := s.flushWriteBufferLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	if err := s.ensureIDOffsetsLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	if len(s.idOffsets) == 0 {
		s.lock.Unlock()
		return nil
	}
	seen := make(map[int64]struct{}, len(requested))
	tasks := make([]diskRowTask, 0, len(requested))
	for _, hashValue := range requested {
		if _, known := s.knownHashes[hashValue]; !known {
			continue
		}
		intID := s.generateID(hashValue)
		if _, deleted := s.deletedIDs[intID]; deleted {
			continue
		}
		if _, dup := seen[intID]; dup {
			continue
		}
		diskRow, ok := s.idOffsets[intID]
		if !ok {
			continue
		}
		seen[intID] = struct{}{}
		tasks = append(tasks, diskRowTask{diskRow: diskRow, intID: intID, hash: hashValue})
	}
	if len(tasks) == 0 {
		s.lock.Unlock()
		return nil
	}
	dim := s.dimension
	rowSize := int(s.vectorItemSizeLocked())
	dtype := s.vectorDtype
	binSize := int64(s.binCount) * int64(rowSize)
	file, mapped, err := s.ensureReadFileLocked(binSize)
	if err != nil {
		s.lock.Unlock()
		return err
	}
	s.ioMu.RLock()
	s.lock.Unlock()
	defer s.ioMu.RUnlock()

	batch := make(map[string][]float32, min(safeBatchSize, len(tasks)))
	err = readDiskRowsSequential(file, mapped, binSize, tasks, dim, rowSize, dtype, func(task diskRowTask, vec []float32) error {
		copied := make([]float32, dim)
		copy(copied, vec)
		normalizeVector(copied)
		batch[task.hash] = copied
		if len(batch) >= safeBatchSize {
			if cbErr := fn(batch); cbErr != nil {
				return cbErr
			}
			batch = make(map[string][]float32, safeBatchSize)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(batch) != 0 {
		if err := fn(batch); err != nil {
			return err
		}
	}
	return nil
}

// FillVectorsByIDs 将按字符串 ID 命中的向量直接顺序读入扁平目标矩阵 dst，跳过中间 map 与切片分配
func (s *VectorStore) FillVectorsByIDs(ids []string, typedPrefix string, dst []float32, valid []bool, dimension int) error {
	if len(ids) == 0 || dimension <= 0 || dimension != s.dimension {
		return nil
	}
	if len(dst) < len(ids)*dimension || len(valid) < len(ids) {
		return fmt.Errorf("目标矩阵缓冲区长度不足")
	}

	s.lock.Lock()
	if err := s.raiseIfCleanupCheckpointBrokenLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	if err := s.flushWriteBufferLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	if err := s.ensureIDOffsetsLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	if len(s.idOffsets) == 0 {
		s.lock.Unlock()
		return nil
	}

	tasks := make([]diskRowTask, 0, len(ids))
	resolveID := func(raw string) (int64, int64, bool) {
		trimmed := strings.TrimFunc(raw, pyIsSpace)
		if trimmed == "" {
			return 0, 0, false
		}
		if _, known := s.knownHashes[trimmed]; !known {
			return 0, 0, false
		}
		intID := s.generateID(trimmed)
		if _, deleted := s.deletedIDs[intID]; deleted {
			return 0, 0, false
		}
		diskRow, ok := s.idOffsets[intID]
		if !ok {
			return 0, 0, false
		}
		return intID, diskRow, true
	}

	for pos, id := range ids {
		if typedPrefix != "" {
			if intID, diskRow, ok := resolveID(typedPrefix + id); ok {
				tasks = append(tasks, diskRowTask{diskRow: diskRow, intID: intID, targetIdx: pos})
				continue
			}
		}
		if intID, diskRow, ok := resolveID(id); ok {
			tasks = append(tasks, diskRowTask{diskRow: diskRow, intID: intID, targetIdx: pos})
		}
	}
	if len(tasks) == 0 {
		s.lock.Unlock()
		return nil
	}

	rowSize := int(s.vectorItemSizeLocked())
	dtype := s.vectorDtype
	binSize := int64(s.binCount) * int64(rowSize)
	file, mapped, err := s.ensureReadFileLocked(binSize)
	if err != nil {
		s.lock.Unlock()
		return err
	}
	s.ioMu.RLock()
	s.lock.Unlock()
	defer s.ioMu.RUnlock()

	return readDiskRowsSequential(file, mapped, binSize, tasks, dimension, rowSize, dtype, func(task diskRowTask, vec []float32) error {
		target := dst[task.targetIdx*dimension : (task.targetIdx+1)*dimension]
		copy(target, vec)
		inv := computeInvNorm(target)
		if inv != 1 {
			if inv == 0 {
				clear(target)
			} else {
				for i := range target {
					target[i] *= inv
				}
			}
		}
		valid[task.targetIdx] = true
		return nil
	})
}

// AccumulateDeconedWeightedByIDs 流式读取指定 ID 对应向量，按 (v - coneShift)/||v - coneShift||
// 与权重矩阵 weights（行优先 len(ids) x topicCount）直接累加到 outAcc（topicCount x dim），
// 无需在内存中保留第二份全量段落向量矩阵。
func (s *VectorStore) AccumulateDeconedWeightedByIDs(
	ids []string,
	weights []float32,
	topicCount int,
	coneShift []float32,
	outAcc []float32,
	outWeightSum []float64,
) error {
	if len(ids) == 0 || topicCount <= 0 {
		return nil
	}
	dim := s.dimension
	if len(weights) < len(ids)*topicCount || len(outAcc) < topicCount*dim || len(outWeightSum) < topicCount {
		return fmt.Errorf("加权累加缓冲区长度不足")
	}

	s.lock.Lock()
	if err := s.raiseIfCleanupCheckpointBrokenLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	if err := s.flushWriteBufferLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	if err := s.ensureIDOffsetsLocked(); err != nil {
		s.lock.Unlock()
		return err
	}
	if len(s.idOffsets) == 0 {
		s.lock.Unlock()
		return nil
	}
	tasks := make([]diskRowTask, 0, len(ids))
	for pos, raw := range ids {
		trimmed := strings.TrimFunc(raw, pyIsSpace)
		if trimmed == "" {
			continue
		}
		if _, known := s.knownHashes[trimmed]; !known {
			continue
		}
		intID := s.generateID(trimmed)
		if _, deleted := s.deletedIDs[intID]; deleted {
			continue
		}
		diskRow, ok := s.idOffsets[intID]
		if !ok {
			continue
		}
		tasks = append(tasks, diskRowTask{diskRow: diskRow, intID: intID, targetIdx: pos})
	}
	if len(tasks) == 0 {
		s.lock.Unlock()
		return nil
	}
	rowSize := int(s.vectorItemSizeLocked())
	dtype := s.vectorDtype
	binSize := int64(s.binCount) * int64(rowSize)
	file, mapped, err := s.ensureReadFileLocked(binSize)
	if err != nil {
		s.lock.Unlock()
		return err
	}
	s.ioMu.RLock()
	s.lock.Unlock()
	defer s.ioMu.RUnlock()

	hasShift := false
	for _, v := range coneShift {
		if v != 0 {
			hasShift = true
			break
		}
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].diskRow < tasks[j].diskRow
	})

	fullMapped := int64(len(mapped)) >= binSize && binSize > 0
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if !fullMapped || len(tasks) < 2048 || workers <= 1 {
		workers = 1
	}

	runSlice := func(subTasks []diskRowTask, localAcc []float32, localWeightSum []float64, localScaledSum []float64) error {
		tmp := make([]float32, dim)
		return readDiskRowsSequential(file, mapped, binSize, subTasks, dim, rowSize, dtype, func(task diskRowTask, vec []float32) error {
			pos := task.targetIdx
			wRow := weights[pos*topicCount : (pos+1)*topicCount]
			// 规范化原始向量并计算去锥后的单位向量归一化因子
			vecInv := computeInvNorm(vec)
			src := vec
			if vecInv != 1 {
				if vecInv == 0 {
					clear(tmp)
				} else {
					for d := 0; d < dim; d++ {
						tmp[d] = vec[d] * vecInv
					}
				}
				src = tmp
			}
			var inv float32 = 1
			if hasShift {
				var sumSq float64
				for d := 0; d < dim; d++ {
					diff := float64(src[d] - coneShift[d])
					sumSq += diff * diff
				}
				norm := math.Sqrt(sumSq)
				if norm > 1e-8 {
					inv = float32(1.0 / norm)
				} else {
					inv = 0
				}
			}
			for t := 0; t < topicCount; t++ {
				w := float64(wRow[t])
				localWeightSum[t] += w
				scaled := float32(w) * inv
				if scaled != 0 {
					localScaledSum[t] += float64(scaled)
					axpyFloat32Fast(localAcc[t*dim:(t+1)*dim], src, scaled)
				}
			}
			return nil
		})
	}

	scaledSum := make([]float64, topicCount)
	if workers == 1 {
		if err := runSlice(tasks, outAcc, outWeightSum, scaledSum); err != nil {
			return err
		}
	} else {
		partialAcc := make([][]float32, workers)
		partialWSum := make([][]float64, workers)
		partialSSum := make([][]float64, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		chunk := (len(tasks) + workers - 1) / workers
		for w := 0; w < workers; w++ {
			start := w * chunk
			if start >= len(tasks) {
				break
			}
			end := min(start+chunk, len(tasks))
			partialAcc[w] = make([]float32, topicCount*dim)
			partialWSum[w] = make([]float64, topicCount)
			partialSSum[w] = make([]float64, topicCount)
			wg.Add(1)
			go func(wi, s, e int) {
				defer wg.Done()
				errs[wi] = runSlice(tasks[s:e], partialAcc[wi], partialWSum[wi], partialSSum[wi])
			}(w, start, end)
		}
		wg.Wait()
		for w := 0; w < workers; w++ {
			if errs[w] != nil {
				return errs[w]
			}
			if partialAcc[w] == nil {
				continue
			}
			for t := 0; t < topicCount; t++ {
				outWeightSum[t] += partialWSum[w][t]
				scaledSum[t] += partialSSum[w][t]
			}
			axpyFloat32Fast(outAcc, partialAcc[w], 1)
		}
	}
	if hasShift {
		for t := 0; t < topicCount; t++ {
			if scaledSum[t] != 0 {
				axpyFloat32Fast(outAcc[t*dim:(t+1)*dim], coneShift, -float32(scaledSum[t]))
			}
		}
	}
	return nil
}

// ensureIDOffsetsLocked 建立磁盘 ID 到行号的唯一映射，对齐 _ensure_id_offsets_unlocked
func (s *VectorStore) ensureIDOffsetsLocked() error {
	if s.dataDir == "" {
		return fmt.Errorf("No data_dir")
	}
	_, binExists, err := statSize(s.binPath())
	if err != nil {
		return err
	}
	_, idsExists, err := statSize(s.idsBinPath())
	if err != nil {
		return err
	}
	if !binExists && !idsExists {
		s.idOffsets = map[int64]int64{}
		s.idOffsetsCount = 0
		return nil
	}
	if !s.vectorPairMatches(s.binPath(), s.idsBinPath(), -1, s.dimension) {
		return fmt.Errorf("向量数据文件与 ID 文件不一致，拒绝恢复")
	}
	idsSize, err := fileSizeOrZero(s.idsBinPath())
	if err != nil {
		return err
	}
	count := int(idsSize / 8)
	if s.idOffsetsCount == count {
		return nil
	}
	rawIDs, err := readVectorIDFile(s.idsBinPath())
	if err != nil {
		return err
	}
	offsets := make(map[int64]int64, len(rawIDs))
	for offset, intID := range rawIDs {
		if _, duplicate := offsets[intID]; duplicate {
			return fmt.Errorf("向量磁盘文件存在重复 int64 ID: %d", intID)
		}
		offsets[intID] = int64(offset)
	}
	s.idOffsets = offsets
	s.idOffsetsCount = len(rawIDs)
	return nil
}

// readPersistedVectorsLocked 按磁盘顺序块读指定 ID 的持久化向量（含 tombstone），对齐 _read_persisted_vectors_unlocked
func (s *VectorStore) readPersistedVectorsLocked(intIDs map[int64]struct{}) (map[int64][]float32, error) {
	result := make(map[int64][]float32, len(intIDs))
	if len(intIDs) == 0 {
		return result, nil
	}
	if err := s.ensureIDOffsetsLocked(); err != nil {
		return nil, err
	}
	if len(s.idOffsets) == 0 {
		return result, nil
	}
	tasks := make([]diskRowTask, 0, len(intIDs))
	for intID := range intIDs {
		diskRow, ok := s.idOffsets[intID]
		if !ok {
			continue
		}
		tasks = append(tasks, diskRowTask{diskRow: diskRow, intID: intID})
	}
	if len(tasks) == 0 {
		return result, nil
	}
	file, err := os.Open(s.binPath())
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	rowSize := int(s.vectorItemSizeLocked())
	binSize := int64(s.binCount) * int64(rowSize)
	if binSize <= 0 {
		if sz, szErr := fileSizeOrZero(s.binPath()); szErr == nil {
			binSize = sz
		}
	}
	err = readDiskRowsSequential(file, nil, binSize, tasks, s.dimension, rowSize, s.vectorDtype, func(task diskRowTask, vec []float32) error {
		copied := make([]float32, s.dimension)
		copy(copied, vec)
		result[task.intID] = copied
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// IsTombstoned 判断字符串 ID 是否已被软删除，对齐 is_tombstoned
func (s *VectorStore) IsTombstoned(hashValue string) (bool, error) {
	if hashValue == "" {
		return false, fmt.Errorf("Vector ID must be a non-empty string")
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if _, known := s.knownHashes[hashValue]; !known {
		return false, nil
	}
	_, deleted := s.deletedIDs[s.generateID(hashValue)]
	return deleted, nil
}

// HasData 判断元数据文件是否存在，对齐 has_data
func (s *VectorStore) HasData() bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	_, exists, err := statSize(s.metadataPath())
	return err == nil && exists
}

// NumVectors 返回活动向量数量，对齐 num_vectors
func (s *VectorStore) NumVectors() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	return len(s.knownHashes) - len(s.deletedIDs)
}

// Contains 判断字符串 ID 是否可用，对齐 __contains__
func (s *VectorStore) Contains(hashValue string) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	if _, known := s.knownHashes[hashValue]; !known {
		return false
	}
	_, deleted := s.deletedIDs[s.generateID(hashValue)]
	return !deleted
}

// NeedsTraining 判断是否达到训练阈值，对齐 needs_training
func (s *VectorStore) NeedsTraining(minSamples int) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	// 对齐 Python：min_train_threshold 是下限，运行期阈值只能抬高门槛
	threshold := max(1, s.minTrainThreshold, minSamples)
	active := len(s.knownHashes) - len(s.deletedIDs)
	return !s.trained && active >= threshold
}
