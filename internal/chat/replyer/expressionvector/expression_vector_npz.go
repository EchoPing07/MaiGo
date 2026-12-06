package expressionvector

import (
	"MaiGo/internal/common/fileio"
	"archive/zip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// expressionVectorArray 是对 numpy 二维 float32 矩阵的最小子集表示，行优先存储
type expressionVectorArray struct {
	rows int
	cols int
	data [][]float32
}

func (a expressionVectorArray) row(index int) []float32 {
	if index < 0 || index >= a.rows {
		return nil
	}
	return a.data[index]
}

// writeExpressionVectorNPZ 按 numpy savez 的格式写 npz，键名会自动补 .npy 后缀
func writeExpressionVectorNPZ(path string, arrays map[string]expressionVectorArray) error {
	_, err := writeExpressionVectorNPZInternal(path, arrays, false)
	return err
}

// writeExpressionVectorNPZWithDigest 写入 npz 并在单次序列化中同步计算 SHA-256 摘要
func writeExpressionVectorNPZWithDigest(path string, arrays map[string]expressionVectorArray) ([32]byte, error) {
	return writeExpressionVectorNPZInternal(path, arrays, true)
}

func writeExpressionVectorNPZInternal(path string, arrays map[string]expressionVectorArray, computeDigest bool) ([32]byte, error) {
	if len(arrays) == 0 {
		return [32]byte{}, fmt.Errorf("表达向量索引没有可写入的数组")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return [32]byte{}, err
	}
	temp, err := os.CreateTemp(dir, ".expression-vectors-*.npz.tmp")
	if err != nil {
		return [32]byte{}, err
	}
	tempPath := temp.Name()
	committed := false
	defer func() {
		_ = temp.Close()
		if !committed {
			_ = os.Remove(tempPath)
		}
	}()

	counter := &expressionVectorOffsetWriter{Writer: temp}
	writer := zip.NewWriter(counter)
	keys := make([]string, 0, len(arrays))
	for key := range arrays {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	buffer := make([]byte, 32*1024)
	var digest hash.Hash
	if computeDigest {
		digest = sha256.New()
	}
	for _, key := range keys {
		if strings.TrimSpace(key) == "" {
			return [32]byte{}, fmt.Errorf("表达向量索引数组键为空")
		}
		// Flush any prior body; CreateHeader closes its data descriptor.
		if err := writer.Flush(); err != nil {
			return [32]byte{}, err
		}
		name := key + ".npy"
		// Four-byte alignment is needed for a read-only float32 view. ZIP
		// readers ignore this optional alignment extra field.
		padding := (4 - (counter.offset+30+len(name)+6)%4) % 4
		extra := []byte{0x1e, 0xa1, byte(padding + 2), 0, 4, 0}
		extra = append(extra, make([]byte, padding)...)
		entry, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Extra: extra})
		if err != nil {
			return [32]byte{}, err
		}
		var target io.Writer = entry
		if digest != nil {
			_, _ = fmt.Fprintf(digest, "%d:%s", len(key), key)
			target = io.MultiWriter(entry, digest)
		}
		if err := writeExpressionVectorNPY(target, arrays[key], buffer); err != nil {
			return [32]byte{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return [32]byte{}, err
	}
	if err := temp.Sync(); err != nil {
		return [32]byte{}, err
	}
	fileio.DropCache(temp)
	if err := temp.Close(); err != nil {
		return [32]byte{}, err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return [32]byte{}, err
	}
	committed = true
	if digest != nil {
		return [32]byte(digest.Sum(nil)), nil
	}
	return [32]byte{}, nil
}

type expressionVectorOffsetWriter struct {
	io.Writer
	offset int
}

func (w *expressionVectorOffsetWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.offset += n
	return n, err
}

// readExpressionVectorNPZ 读取 npz 中的全部二维 float32 数组
func readExpressionVectorNPZ(path string) (map[string]expressionVectorArray, error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	arrays := make(map[string]expressionVectorArray, len(reader.File))
	for _, file := range reader.File {
		if !strings.HasSuffix(file.Name, ".npy") {
			continue
		}
		key := strings.TrimSuffix(file.Name, ".npy")
		if strings.TrimSpace(key) == "" {
			continue
		}
		handle, err := file.Open()
		if err != nil {
			return nil, err
		}
		raw, readErr := io.ReadAll(handle)
		closeErr := handle.Close()
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		array, err := decodeExpressionVectorNPY(raw)
		if err != nil {
			return nil, fmt.Errorf("表达向量索引数组 %s 解析失败: %w", key, err)
		}
		arrays[key] = array
	}
	return arrays, nil
}

var (
	npyDescrPattern   = regexp.MustCompile(`'descr'\s*:\s*'([^']+)'`)
	npyFortranPattern = regexp.MustCompile(`'fortran_order'\s*:\s*(True|False)`)
	npyShapePattern   = regexp.MustCompile(`'shape'\s*:\s*\(([^)]*)\)`)
)

const expressionVectorNPYMagic = "\x93NUMPY"

func writeExpressionVectorNPY(writer io.Writer, array expressionVectorArray, buffer []byte) error {
	header := fmt.Sprintf("{'descr': '<f4', 'fortran_order': False, 'shape': (%d, %d), }", array.rows, array.cols)
	padding := (64 - ((10 + len(header) + 1) % 64)) % 64
	header += strings.Repeat(" ", padding) + "\n"
	prefix := append([]byte(expressionVectorNPYMagic), 1, 0)
	prefix = binary.LittleEndian.AppendUint16(prefix, uint16(len(header)))
	if _, err := writer.Write(append(prefix, header...)); err != nil {
		return err
	}
	used := 0
	for _, row := range array.data {
		for _, value := range row {
			binary.LittleEndian.PutUint32(buffer[used:], math.Float32bits(value))
			used += 4
			if used == len(buffer) {
				if _, err := writer.Write(buffer); err != nil {
					return err
				}
				used = 0
			}
		}
	}
	if used == 0 {
		return nil
	}
	_, err := writer.Write(buffer[:used])
	return err
}

func decodeExpressionVectorNPY(raw []byte) (expressionVectorArray, error) {
	if len(raw) < 10 || string(raw[:6]) != expressionVectorNPYMagic {
		return expressionVectorArray{}, fmt.Errorf("不是合法的 npy 文件")
	}
	major := int(raw[6])
	var headerLength int
	var headerStart int
	switch major {
	case 1:
		headerLength = int(binary.LittleEndian.Uint16(raw[8:10]))
		headerStart = 10
	case 2, 3:
		if len(raw) < 12 {
			return expressionVectorArray{}, fmt.Errorf("npy 头部长度不足")
		}
		headerLength = int(binary.LittleEndian.Uint32(raw[8:12]))
		headerStart = 12
	default:
		return expressionVectorArray{}, fmt.Errorf("不支持的 npy 版本: %d", major)
	}
	if headerLength <= 0 || headerLength > 1<<20 || headerStart+headerLength > len(raw) {
		return expressionVectorArray{}, fmt.Errorf("npy 头部长度异常: %d", headerLength)
	}
	header := string(raw[headerStart : headerStart+headerLength])
	descrMatch := npyDescrPattern.FindStringSubmatch(header)
	if len(descrMatch) != 2 {
		return expressionVectorArray{}, fmt.Errorf("npy 缺少 descr")
	}
	fortranMatch := npyFortranPattern.FindStringSubmatch(header)
	if len(fortranMatch) == 2 && fortranMatch[1] == "True" {
		return expressionVectorArray{}, fmt.Errorf("不支持 Fortran 顺序的 npy 数组")
	}
	shapeMatch := npyShapePattern.FindStringSubmatch(header)
	if len(shapeMatch) != 2 {
		return expressionVectorArray{}, fmt.Errorf("npy 缺少 shape")
	}
	shapeParts := strings.Split(shapeMatch[1], ",")
	dimensions := make([]int, 0, 2)
	for _, part := range shapeParts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return expressionVectorArray{}, fmt.Errorf("npy shape 非法: %q", shapeMatch[1])
		}
		dimensions = append(dimensions, value)
	}
	if len(dimensions) != 2 {
		return expressionVectorArray{}, fmt.Errorf("表达向量数组必须是二维: %v", dimensions)
	}
	rows, cols := dimensions[0], dimensions[1]
	dataOffset := headerStart + headerLength
	descr := descrMatch[1]
	order := byte('<')
	if len(descr) > 0 && (descr[0] == '<' || descr[0] == '>' || descr[0] == '|') {
		order = descr[0]
		descr = descr[1:]
	}
	if order == '>' {
		return expressionVectorArray{}, fmt.Errorf("不支持大端 npy 数组")
	}
	var elementSize int
	var isFloat64 bool
	switch descr {
	case "f4":
		elementSize = 4
	case "f8":
		elementSize = 8
		isFloat64 = true
	default:
		return expressionVectorArray{}, fmt.Errorf("不支持的 npy dtype: %s", descr)
	}
	payloadSize := len(raw) - dataOffset
	if (rows > 0 && (cols == 0 || cols > payloadSize/elementSize/rows)) || rows*cols*elementSize != payloadSize {
		return expressionVectorArray{}, fmt.Errorf("npy 数据长度不匹配: shape=%dx%d data=%d", rows, cols, len(raw)-dataOffset)
	}
	total := rows * cols
	slab := make([]float32, total)
	payload := raw[dataOffset:]
	if !isFloat64 {
		for i := 0; i < total; i++ {
			off := i * 4
			slab[i] = math.Float32frombits(binary.LittleEndian.Uint32(payload[off : off+4]))
		}
	} else {
		for i := 0; i < total; i++ {
			off := i * 8
			slab[i] = float32(math.Float64frombits(binary.LittleEndian.Uint64(payload[off : off+8])))
		}
	}
	data := make([][]float32, rows)
	for index := 0; index < rows; index++ {
		start := index * cols
		data[index] = slab[start : start+cols : start+cols]
	}
	return expressionVectorArray{rows: rows, cols: cols, data: data}, nil
}
