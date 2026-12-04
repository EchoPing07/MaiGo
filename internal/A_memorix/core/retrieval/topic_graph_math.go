package retrieval

import (
	"math"
	"runtime"
	"sort"
	"sync"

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
	work := m.rows * m.cols * other.cols
	if work >= 500_000 {
		left := blas32.General{Data: m.data, Rows: m.rows, Cols: m.cols, Stride: m.cols}
		right := blas32.General{Data: other.data, Rows: other.rows, Cols: other.cols, Stride: other.cols}
		target := blas32.General{Data: out.data, Rows: out.rows, Cols: out.cols, Stride: out.cols}
		blas32.Gemm(blas.NoTrans, blas.NoTrans, 1, left, right, 0, target)
		return out
	}
	multiplyRows := func(start, end int) {
		for i := start; i < end; i++ {
			left := m.row(i)
			target := out.row(i)
			for k, value := range left {
				if value == 0 {
					continue
				}
				right := other.data[k*other.cols : (k+1)*other.cols]
				for j := 0; j < len(right); j++ {
					target[j] += value * right[j]
				}
			}
		}
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if work < 2_000_000 || workers <= 1 {
		multiplyRows(0, m.rows)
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
		go func(start, end int) {
			defer wg.Done()
			multiplyRows(start, end)
		}(start, end)
	}
	wg.Wait()
	return out
}

func (m *denseMatrix) multiplyVector(vec []float32) []float32 {
	out := make([]float32, m.rows)
	if m.rows == 0 || m.cols == 0 {
		return out
	}
	if len(vec) < m.cols {
		return out
	}
	matrix := blas32.General{Data: m.data, Rows: m.rows, Cols: m.cols, Stride: m.cols}
	input := blas32.Vector{Data: vec, N: m.cols, Inc: 1}
	output := blas32.Vector{Data: out, N: m.rows, Inc: 1}
	blas32.Gemv(blas.NoTrans, 1, matrix, input, 0, output)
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
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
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
