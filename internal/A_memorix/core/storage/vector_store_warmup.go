package storage

// A_memorix 向量储水池采样、训练与索引预热
// 对齐 Python 的 _update_reservoir / _train_and_replay / warmup_index

import (
	"math/rand"
	"time"

	"go.uber.org/zap"
)

// updateReservoirLocked 维护储水池采样，对齐 _update_reservoir
func (s *VectorStore) updateReservoirLocked(vectors [][]float32) {
	for _, vector := range vectors {
		s.seenCountForReservoir++
		if len(s.reservoir) < VectorReservoirCapacity {
			s.reservoir = append(s.reservoir, append([]float32(nil), vector...))
			continue
		}
		if s.seenCountForReservoir <= VectorReservoirSampleScope {
			position := randomIntn(s.seenCountForReservoir)
			if position < VectorReservoirCapacity {
				s.reservoir[position] = append([]float32(nil), vector...)
			}
		}
	}
}

// randomIntn 返回 [0, limit) 的伪随机数，limit 必须为正
func randomIntn(limit int) int {
	if limit <= 1 {
		return 0
	}
	return int(rand.Int63n(int64(limit)))
}

// trainAndReplayLocked 训练并回放磁盘向量，对齐 _train_and_replay_unlocked
// Go 版本没有量化索引，训练等价于「切换到精确索引 + 按磁盘回放」
func (s *VectorStore) trainAndReplayLocked() {
	if len(s.reservoir) == 0 {
		zap.L().Warn("No training data available.")
		return
	}
	if err := s.forceTrainSmallDataLocked(); err != nil {
		zap.L().Error("Replay failed, keeping fallback index as backup", zap.Error(err))
	}
}

// persistedIndexIDsLocked 校验向量文件与 ID 文件的行数，再读取索引 ID。
func (s *VectorStore) persistedIndexIDsLocked() ([]int64, error) {
	vectorBytes, idBytes, err := s.vectorPairSizesLocked()
	if err != nil {
		return nil, err
	}
	if vectorBytes == 0 && idBytes == 0 {
		return nil, nil
	}
	return readVectorIDFile(s.idsBinPath())
}

func (s *VectorStore) indexPersistedIDsLocked(ids []int64) {
	itemSize := s.vectorItemSizeLocked()
	for index, id := range ids {
		if _, deleted := s.deletedIDs[id]; deleted {
			continue
		}
		if _, exists := s.entries[id]; exists {
			continue
		}
		s.entries[id] = vectorIndexEntry{offset: int64(index) * itemSize, normalize: true}
		s.entryOrder = append(s.entryOrder, id)
	}
	s.invalidateScanSnapshotLocked()
}

// bootstrapFallbackLocked 从磁盘自举回退索引，对齐 _bootstrap_fallback_from_disk_unlocked
func (s *VectorStore) bootstrapFallbackLocked() error {
	ids, err := s.persistedIndexIDsLocked()
	if err != nil {
		return err
	}
	s.indexPersistedIDsLocked(ids)
	return nil
}

// forceTrainSmallDataLocked 重放磁盘行位置，完成精确索引初始化。
func (s *VectorStore) forceTrainSmallDataLocked() error {
	ids, err := s.persistedIndexIDsLocked()
	if err != nil {
		return err
	}
	s.reservoir = nil
	if len(ids) == 0 {
		return nil
	}
	s.entries = make(map[int64]vectorIndexEntry, len(ids))
	s.entryOrder = make([]int64, 0, len(ids))
	s.indexPersistedIDsLocked(ids)
	s.trained = true
	return nil
}

// WarmupIndex 预热索引，对齐 warmup_index 的返回结构
func (s *VectorStore) WarmupIndex(forceTrain bool) map[string]any {
	started := time.Now()
	s.lock.Lock()
	err := s.warmupLocked(forceTrain)
	duration := float64(time.Since(started).Microseconds()) / 1000.0
	summary := map[string]any{
		"ok":              err == nil,
		"trained":         s.trained,
		"index_ntotal":    s.indexNtotal(),
		"fallback_ntotal": s.fallbackNtotal(),
		"bin_count":       s.binCount,
		"duration_ms":     duration,
		"error":           nil,
	}
	if err != nil {
		summary["error"] = err.Error()
	}
	s.lock.Unlock()
	return summary
}

// warmupLocked 执行预热流程，调用方需持有锁
func (s *VectorStore) warmupLocked(forceTrain bool) error {
	if err := s.raiseIfCleanupCheckpointBrokenLocked(); err != nil {
		return err
	}
	if err := s.flushWriteBufferLocked(); err != nil {
		return err
	}
	binSize, err := fileSizeOrZero(s.binPath())
	if err != nil {
		return err
	}
	s.binCount = int(binSize / s.vectorItemSizeLocked())

	needsBootstrap := s.binCount > 0 && s.fallbackNtotal() == 0 && (!s.trained || s.indexNtotal() == 0)
	if needsBootstrap {
		if err := s.bootstrapFallbackLocked(); err != nil {
			return err
		}
	}
	minTrain := max(1, s.minTrainThreshold)
	needsTrain := forceTrain && s.binCount >= minTrain && !s.trained
	if needsTrain {
		if err := s.forceTrainSmallDataLocked(); err != nil {
			return err
		}
	}
	return nil
}
