package retrieval

import (
	"math"
	"sort"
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
	for i := 0; i < m.rows; i++ {
		left := m.row(i)
		target := out.row(i)
		for k, value := range left {
			if value == 0 {
				continue
			}
			right := other.data[k*other.cols : (k+1)*other.cols]
			for j, rv := range right {
				target[j] += value * rv
			}
		}
	}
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
	if cols == 0 {
		return out
	}
	for i := 0; i < rows; i++ {
		base := sims[i*cols : (i+1)*cols]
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
			out[i*cols+j] = weight
			sum += weight
		}
		if sum < 1e-8 {
			sum = 1e-8
		}
		for j := 0; j < cols; j++ {
			out[i*cols+j] /= sum
		}
	}
	return out
}
