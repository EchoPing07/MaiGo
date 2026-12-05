package retrieval

import (
	"math"
	"runtime"
	"sort"
	"sync"

	"MaiGo/internal/A_memorix/core/storage"

	"gonum.org/v1/gonum/blas"
	"gonum.org/v1/gonum/blas/blas32"
)

type denseMatrix struct {
	rows int
	cols int
	data []float32
}

func newDenseMatrix(rows, cols int) *denseMatrix {
	if rows < 0 || cols < 0 {
		rows, cols = 0, 0
	}
	return &denseMatrix{rows: rows, cols: cols, data: make([]float32, rows*cols)}
}

func newDenseMatrixFromRows(values [][]float32, cols int) *denseMatrix {
	m := newDenseMatrix(len(values), cols)
	for i, row := range values {
		copy(m.data[i*cols:(i+1)*cols], row)
	}
	return m
}

func (m *denseMatrix) at(row, col int) float32 { return m.data[row*m.cols+col] }

func (m *denseMatrix) set(row, col int, value float32) { m.data[row*m.cols+col] = value }

func (m *denseMatrix) row(row int) []float32 { return m.data[row*m.cols : (row+1)*m.cols] }

func (m *denseMatrix) clone() *denseMatrix {
	out := newDenseMatrix(m.rows, m.cols)
	copy(out.data, m.data)
	return out
}

func (m *denseMatrix) multiply(other *denseMatrix) *denseMatrix {
	if m.cols != other.rows {
		return newDenseMatrix(m.rows, other.cols)
	}
	out := newDenseMatrix(m.rows, other.cols)
	if m.rows == 0 || out.cols == 0 || m.cols == 0 {
		return out
	}
	// 针对短高×长宽矩阵（如 K×N 乘 N×D，K<=64）使用多核 AVX2 AXPY，避免单线程纯 Go BLAS 瓶颈
	if m.rows <= 64 && other.cols >= 64 && m.cols >= 128 {
		workers := runtime.GOMAXPROCS(0)
		if workers > 8 {
			workers = 8
		}
		if workers > m.rows {
			workers = m.rows
		}
		if workers <= 1 {
			multiplyAxpyRange(m, other, out, 0, m.rows)
			return out
		}
		var wg sync.WaitGroup
		chunk := (m.rows + workers - 1) / workers
		for start := 0; start < m.rows; start += chunk {
			end := start + chunk
			if end > m.rows {
				end = m.rows
			}
			wg.Add(1)
			go func(s, e int) {
				defer wg.Done()
				multiplyAxpyRange(m, other, out, s, e)
			}(start, end)
		}
		wg.Wait()
		return out
	}
	work := m.rows * m.cols * other.cols
	if work >= 500_000 {
		parallelSGEMMRows(m.data, m.rows, m.cols, other.data, other.rows, other.cols, blas.NoTrans, out.data)
		return out
	}
	for i := 0; i < m.rows; i++ {
		left := m.row(i)
		target := out.row(i)
		for k, value := range left {
			if value == 0 {
				continue
			}
			storage.AxpyFloat32(target, other.row(k), value)
		}
	}
	return out
}

// weightedSumRows 按输入行切分多核并行计算 out[k] = sum_i w(i, k) * X[i]。
// 每个 worker 仅维护 outRows*dim 的 L2 局部累加器，全进程只扫描 1 遍输入矩阵 X。
func weightedSumRows(numItems, outRows, dim int, accumulate func(start, end int, localOut []float32)) *denseMatrix {
	out := newDenseMatrix(outRows, dim)
	if numItems <= 0 || outRows <= 0 || dim <= 0 {
		return out
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers <= 1 || numItems < 1024 {
		accumulate(0, numItems, out.data)
		return out
	}
	partials := make([][]float32, workers)
	var wg sync.WaitGroup
	chunk := (numItems + workers - 1) / workers
	for w := 0; w < workers; w++ {
		start := w * chunk
		if start >= numItems {
			break
		}
		end := start + chunk
		if end > numItems {
			end = numItems
		}
		partials[w] = make([]float32, outRows*dim)
		wg.Add(1)
		go func(wi, s, e int) {
			defer wg.Done()
			accumulate(s, e, partials[wi])
		}(w, start, end)
	}
	wg.Wait()
	for _, partial := range partials {
		if partial != nil {
			storage.AxpyFloat32(out.data, partial, 1)
		}
	}
	return out
}

func multiplyAxpyRange(m, other, out *denseMatrix, rStart, rEnd int) {
	inner := m.cols
	for k := 0; k < inner; k++ {
		src := other.row(k)
		for i := rStart; i < rEnd; i++ {
			if w := m.data[i*inner+k]; w != 0 {
				storage.AxpyFloat32(out.row(i), src, w)
			}
		}
	}
}

// multiplyTransB 计算 m * other^T，使用多核 4 路 SIMD 点积加速且不构造转置副本
func (m *denseMatrix) multiplyTransB(other *denseMatrix) *denseMatrix {
	if m.cols != other.cols {
		return newDenseMatrix(m.rows, other.rows)
	}
	out := newDenseMatrix(m.rows, other.rows)
	m.multiplyTransBInto(other, out)
	return out
}

func (m *denseMatrix) multiplyTransBInto(other *denseMatrix, out *denseMatrix) {
	if m.rows == 0 || other.rows == 0 || m.cols == 0 {
		return
	}
	outCols := other.rows
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	runRows := func(start, end int) {
		var batch [4]float32
		for i := start; i < end; i++ {
			left := m.row(i)
			dst := out.data[i*outCols : (i+1)*outCols]
			j := 0
			for ; j+3 < outCols; j += 4 {
				storage.DotFloat32Batch4(left, other.row(j), other.row(j+1), other.row(j+2), other.row(j+3), &batch)
				dst[j] = batch[0]
				dst[j+1] = batch[1]
				dst[j+2] = batch[2]
				dst[j+3] = batch[3]
			}
			for ; j < outCols; j++ {
				dst[j] = storage.DotFloat32(left, other.row(j))
			}
		}
	}
	work := m.rows * m.cols * outCols
	if workers <= 1 || m.rows < 32 || work < 250_000 {
		runRows(0, m.rows)
		return
	}
	if workers > m.rows {
		workers = m.rows
	}
	var wg sync.WaitGroup
	chunk := (m.rows + workers - 1) / workers
	for start := 0; start < m.rows; start += chunk {
		end := start + chunk
		if end > m.rows {
			end = m.rows
		}
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			runRows(s, e)
		}(start, end)
	}
	wg.Wait()
}

func parallelSGEMMRows(aData []float32, aRows, aCols int, bData []float32, bRows, bCols int, transB blas.Transpose, outData []float32) {
	outCols := bCols
	if transB == blas.Trans {
		outCols = bRows
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	work := aRows * aCols * outCols
	if workers <= 1 || aRows < 64 || work < 1_000_000 {
		left := blas32.General{Data: aData, Rows: aRows, Cols: aCols, Stride: aCols}
		right := blas32.General{Data: bData, Rows: bRows, Cols: bCols, Stride: bCols}
		target := blas32.General{Data: outData, Rows: aRows, Cols: outCols, Stride: outCols}
		blas32.Gemm(blas.NoTrans, transB, 1, left, right, 0, target)
		return
	}
	if workers > aRows {
		workers = aRows
	}
	var wg sync.WaitGroup
	chunk := (aRows + workers - 1) / workers
	for start := 0; start < aRows; start += chunk {
		end := start + chunk
		if end > aRows {
			end = aRows
		}
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			rows := e - s
			left := blas32.General{Data: aData[s*aCols : e*aCols], Rows: rows, Cols: aCols, Stride: aCols}
			right := blas32.General{Data: bData, Rows: bRows, Cols: bCols, Stride: bCols}
			target := blas32.General{Data: outData[s*outCols : e*outCols], Rows: rows, Cols: outCols, Stride: outCols}
			blas32.Gemm(blas.NoTrans, transB, 1, left, right, 0, target)
		}(start, end)
	}
	wg.Wait()
}

func (m *denseMatrix) multiplyVector(vec []float32) []float32 {
	out := make([]float32, m.rows)
	if m.rows == 0 || m.cols == 0 || len(vec) < m.cols {
		return out
	}
	v := vec[:m.cols]
	parallelFor(m.rows, func(start, end int) {
		for i := start; i < end; i++ {
			out[i] = storage.DotFloat32(m.row(i), v)
		}
	})
	return out
}

func (m *denseMatrix) transpose() *denseMatrix {
	out := newDenseMatrix(m.cols, m.rows)
	for i := 0; i < m.rows; i++ {
		for j := 0; j < m.cols; j++ {
			out.data[j*out.cols+i] = m.data[i*m.cols+j]
		}
	}
	return out
}

func l2NormalizeRows(m *denseMatrix) ([]float32, []bool) {
	norms := make([]float32, m.rows)
	valid := make([]bool, m.rows)
	for i := 0; i < m.rows; i++ {
		row := m.row(i)
		var sum float64
		for _, value := range row {
			sum += float64(value) * float64(value)
		}
		norm := math.Sqrt(sum)
		if norm > 1e-8 {
			valid[i] = true
			norms[i] = float32(norm)
			for j := range row {
				row[j] = float32(float64(row[j]) / norm)
			}
		} else {
			for j := range row {
				row[j] = 0
			}
		}
	}
	return norms, valid
}

func normalizeVector(values []float32) []float32 {
	var sum float64
	for _, value := range values {
		sum += float64(value) * float64(value)
	}
	norm := math.Sqrt(sum)
	out := make([]float32, len(values))
	if norm <= 1e-8 {
		return out
	}
	for i, value := range values {
		out[i] = float32(float64(value) / norm)
	}
	return out
}

func vectorNorm(values []float32) float64 {
	var sum float64
	for _, value := range values {
		sum += float64(value) * float64(value)
	}
	return math.Sqrt(sum)
}

func dotProduct(left, right []float32) float64 {
	var sum float64
	for i := range left {
		if i >= len(right) {
			break
		}
		sum += float64(left[i]) * float64(right[i])
	}
	return sum
}

func quantileSorted(sortedValues []float64, q float64) float64 {
	n := len(sortedValues)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return sortedValues[0]
	}
	if q <= 0 {
		return sortedValues[0]
	}
	if q >= 1 {
		return sortedValues[n-1]
	}
	position := q * float64(n-1)
	lower := int(math.Floor(position))
	upper := int(math.Ceil(position))
	if lower == upper {
		return sortedValues[lower]
	}
	fraction := position - float64(lower)
	return sortedValues[lower] + (sortedValues[upper]-sortedValues[lower])*fraction
}

func quantile(values []float64, q float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	return quantileSorted(sorted, q)
}

func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	return medianInPlace(sorted)
}

func medianInPlace(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sort.Float64s(values)
	n := len(values)
	if n%2 == 1 {
		return values[n/2]
	}
	return (values[n/2-1] + values[n/2]) / 2
}

func populationStd(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	mean := 0.0
	for _, value := range values {
		mean += value
	}
	mean /= float64(len(values))
	variance := 0.0
	for _, value := range values {
		delta := value - mean
		variance += delta * delta
	}
	return math.Sqrt(variance / float64(len(values)))
}

func populationStdDenseMasked(matrix *denseMatrix, valid []int) float64 {
	total := len(valid) * matrix.cols
	if total == 0 {
		return 0
	}
	mean := 0.0
	for _, row := range valid {
		values := matrix.row(row)
		for _, value := range values {
			mean += float64(value)
		}
	}
	mean /= float64(total)
	variance := 0.0
	for _, row := range valid {
		values := matrix.row(row)
		for _, value := range values {
			delta := float64(value) - mean
			variance += delta * delta
		}
	}
	return math.Sqrt(variance / float64(total))
}

func quantilesPerRow(sims []float64, rows, cols int, q float64) []float64 {
	out := make([]float64, rows)
	if cols == 0 {
		return out
	}
	scratch := make([]float64, cols)
	for i := 0; i < rows; i++ {
		copy(scratch, sims[i*cols:(i+1)*cols])
		sort.Float64s(scratch)
		out[i] = quantileSorted(scratch, q)
	}
	return out
}

func deterministicSampleIndices(total, maxCount int) []int {
	if total <= 0 || maxCount <= 0 {
		return []int{}
	}
	if total <= maxCount {
		out := make([]int, total)
		for i := range out {
			out[i] = i
		}
		return out
	}
	out := make([]int, maxCount)
	if maxCount == 1 {
		out[0] = 0
		return out
	}
	for i := 0; i < maxCount; i++ {
		out[i] = int(float64(i) * float64(total-1) / float64(maxCount-1))
	}
	return out
}

func softmaxRows(sims []float64, rows, cols int, temperature float64) []float64 {
	out := make([]float64, rows*cols)
	copy(out, sims[:rows*cols])
	softmaxRowsInPlace(out, rows, cols, temperature)
	return out
}

func softmaxRowsInPlace(values []float64, rows, cols int, temperature float64) {
	if cols == 0 {
		return
	}
	for i := 0; i < rows; i++ {
		base := values[i*cols : (i+1)*cols]
		maxValue := base[0]
		for _, value := range base[1:] {
			if value > maxValue {
				maxValue = value
			}
		}
		sum := 0.0
		for j, value := range base {
			shifted := (value - maxValue) / temperature
			if shifted < -30 {
				shifted = -30
			}
			if shifted > 0 {
				shifted = 0
			}
			weight := math.Exp(shifted)
			base[j] = weight
			sum += weight
		}
		if sum < 1e-8 {
			sum = 1e-8
		}
		for j := 0; j < cols; j++ {
			base[j] /= sum
		}
	}
}

func parallelFor(total int, fn func(start, end int)) {
	if total <= 0 {
		return
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if workers <= 1 || total < 1024 {
		fn(0, total)
		return
	}
	var wg sync.WaitGroup
	chunk := (total + workers - 1) / workers
	for start := 0; start < total; start += chunk {
		end := start + chunk
		if end > total {
			end = total
		}
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			fn(start, end)
		}(start, end)
	}
	wg.Wait()
}
