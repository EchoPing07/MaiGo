package expressionvector

import (
	"archive/zip"
	"bufio"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"runtime"
	"unsafe"
)

type expressionVectorMapping struct {
	data    []byte
	cleanup runtime.Cleanup
	release func()
}

func mapExpressionVectorFile(file *os.File, length int, temporary bool) (*expressionVectorMapping, error) {
	data, unmap, err := mmapExpressionVectors(file, length)
	if err != nil {
		return nil, err
	}
	backing := &expressionVectorMapping{data: data}
	name := file.Name()
	removeAfterUnmap := temporary && os.Remove(name) != nil
	backing.release = func() {
		unmap()
		if removeAfterUnmap {
			_ = os.Remove(name)
		}
	}
	backing.cleanup = runtime.AddCleanup(backing, func(release func()) { release() }, backing.release)
	return backing, nil
}

func (m *expressionVectorMapping) close() {
	if m != nil {
		m.cleanup.Stop()
		m.release()
	}
}

// rows visits only the accessed pages and shares the mapping across profiles.
// The owner keeps the mapping alive under the persistent store's lock.
func (m *expressionVectorMapping) rows(offset, rows, columns int) expressionVectorArray {
	out := expressionVectorArray{rows: rows, cols: columns, data: make([][]float32, rows)}
	if rows == 0 {
		return out
	}
	data := unsafe.Slice((*float32)(unsafe.Pointer(&m.data[offset])), rows*columns)
	for i := 0; i < rows; i++ {
		start, end := i*columns, (i+1)*columns
		out.data[i] = data[start:end:end]
	}
	return out
}

// offloadDecodedProfiles keeps the normalized representation out of the Go heap.
// The NPZ and manifest remain authoritative, including for rollback and Python.
func offloadDecodedProfiles(profiles map[string]*expressionVectorProfileState) (*expressionVectorMapping, error) {
	size := 0
	for _, profile := range profiles {
		size += profile.vectors.rows * profile.vectors.cols * 4
	}
	if size == 0 {
		return nil, nil
	}
	file, err := os.CreateTemp("", "maigo-expression-vectors-*.bin")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	committed := false
	defer func() {
		if !committed {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	offset := 0
	offsets := make(map[string]int, len(profiles))
	writer := bufio.NewWriterSize(file, 64<<10)
	var bits [4]byte
	for marker, profile := range profiles {
		offsets[marker] = offset
		for _, row := range profile.vectors.data {
			for _, value := range row {
				binary.NativeEndian.PutUint32(bits[:], math.Float32bits(value))
				if _, err := writer.Write(bits[:]); err != nil {
					return nil, err
				}
			}
		}
		offset += profile.vectors.rows * profile.vectors.cols * 4
	}
	if err := writer.Flush(); err != nil {
		return nil, err
	}
	backing, err := mapExpressionVectorFile(file, size, true)
	if err != nil {
		return nil, err
	}
	committed = true
	for marker, profile := range profiles {
		profile.vectors = backing.rows(offsets[marker], profile.vectors.rows, profile.vectors.cols)
		for i := range profile.expressions {
			item := &profile.expressions[i]
			if len(item.Vector) != 0 {
				item.Vector = profile.vectors.row(item.VectorIndex)
			}
		}
	}
	return backing, nil
}

func mapWrittenExpressionVectors(path string, profiles map[string]*expressionVectorProfileState) (*expressionVectorMapping, map[string]expressionVectorArray, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if size := info.Size(); size < 0 || size > int64(math.MaxInt) || binary.NativeEndian.Uint16([]byte{1, 0}) != 1 {
		return nil, nil, fmt.Errorf("当前平台无法直接映射表达向量 NPZ")
	}
	reader, err := zip.NewReader(file, info.Size())
	if err != nil {
		return nil, nil, err
	}
	entries := make(map[string]*zip.File, len(reader.File))
	for _, entry := range reader.File {
		entries[entry.Name] = entry
	}
	backing, err := mapExpressionVectorFile(file, int(info.Size()), false)
	if err != nil {
		return nil, nil, err
	}
	arrays := make(map[string]expressionVectorArray, len(profiles))
	for marker, profile := range profiles {
		vectors := profile.vectors
		if vectors.rows == 0 {
			arrays[marker] = vectors
			continue
		}
		entry := entries[profile.metadata.VectorsKey+".npy"]
		if entry == nil || entry.Method != zip.Store {
			backing.close()
			return nil, nil, fmt.Errorf("无法定位刚写入的表达向量数组: %s", profile.metadata.VectorsKey)
		}
		start, err := entry.DataOffset()
		rawSize := int64(vectors.rows) * int64(vectors.cols) * 4
		offset := start + int64(entry.UncompressedSize64) - rawSize
		if err != nil || offset < start || offset%4 != 0 || offset > info.Size()-rawSize {
			backing.close()
			return nil, nil, fmt.Errorf("刚写入的表达向量数组位置异常: %s", profile.metadata.VectorsKey)
		}
		arrays[marker] = backing.rows(int(offset), vectors.rows, vectors.cols)
	}
	return backing, arrays, nil
}
