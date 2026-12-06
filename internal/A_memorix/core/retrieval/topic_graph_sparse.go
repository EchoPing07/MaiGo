package retrieval

import "sort"

type csrEntry struct {
	row int
	col int
	val float32
}

type csrMatrix struct {
	rows    int
	cols    int
	indptr  []int
	indices []int32
	data    []float32
}

func newCSRMatrix(rows, cols int) *csrMatrix {
	return &csrMatrix{rows: rows, cols: cols, indptr: make([]int, rows+1)}
}

func buildCSR(rows, cols int, entries []csrEntry) *csrMatrix {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].row != entries[j].row {
			return entries[i].row < entries[j].row
		}
		return entries[i].col < entries[j].col
	})
	matrix := newCSRMatrix(rows, cols)
	matrix.indices = make([]int32, 0, len(entries))
	matrix.data = make([]float32, 0, len(entries))
	currentRow := 0
	lastCol := -1
	for _, entry := range entries {
		if entry.row < 0 || entry.row >= rows || entry.col < 0 || entry.col >= cols || entry.val == 0 {
			continue
		}
		for currentRow <= entry.row {
			matrix.indptr[currentRow] = len(matrix.indices)
			currentRow++
			lastCol = -1
		}
		if entry.col == lastCol && len(matrix.indices) > 0 {
			matrix.data[len(matrix.data)-1] += entry.val
			continue
		}
		matrix.indices = append(matrix.indices, int32(entry.col))
		matrix.data = append(matrix.data, entry.val)
		lastCol = entry.col
	}
	for currentRow <= rows {
		matrix.indptr[currentRow] = len(matrix.indices)
		currentRow++
	}
	return matrix
}

func (m *csrMatrix) nnz() int { return len(m.indices) }

func (m *csrMatrix) rowValues(row int) ([]int32, []float32) {
	if m == nil || row < 0 || row >= m.rows {
		return nil, nil
	}
	start, end := m.indptr[row], m.indptr[row+1]
	return m.indices[start:end], m.data[start:end]
}

func (m *csrMatrix) sumRows() []float32 {
	out := make([]float32, m.rows)
	for i := 0; i < m.rows; i++ {
		var sum float32
		for _, value := range m.data[m.indptr[i]:m.indptr[i+1]] {
			sum += value
		}
		out[i] = sum
	}
	return out
}

func (m *csrMatrix) sumCols() []float32 {
	out := make([]float32, m.cols)
	for i := 0; i < m.rows; i++ {
		for k := m.indptr[i]; k < m.indptr[i+1]; k++ {
			out[m.indices[k]] += m.data[k]
		}
	}
	return out
}

func (m *csrMatrix) transpose() *csrMatrix {
	if m == nil {
		return nil
	}
	indptr := make([]int, m.cols+1)
	nnz := 0
	for i := 0; i < m.rows; i++ {
		for k := m.indptr[i]; k < m.indptr[i+1]; k++ {
			col := int(m.indices[k])
			if col < 0 || col >= m.cols || m.data[k] == 0 {
				continue
			}
			indptr[col+1]++
			nnz++
		}
	}
	for i := 1; i <= m.cols; i++ {
		indptr[i] += indptr[i-1]
	}
	indices := make([]int32, nnz)
	data := make([]float32, nnz)
	cursor := append([]int(nil), indptr...)
	for i := 0; i < m.rows; i++ {
		for k := m.indptr[i]; k < m.indptr[i+1]; k++ {
			col := int(m.indices[k])
			val := m.data[k]
			if col < 0 || col >= m.cols || val == 0 {
				continue
			}
			position := cursor[col]
			indices[position] = int32(i)
			data[position] = val
			cursor[col]++
		}
	}
	return &csrMatrix{rows: m.cols, cols: m.rows, indptr: indptr, indices: indices, data: data}
}

func (m *csrMatrix) scaleRows(scale []float32) *csrMatrix {
	out := &csrMatrix{rows: m.rows, cols: m.cols, indptr: append([]int(nil), m.indptr...),
		indices: append([]int32(nil), m.indices...), data: append([]float32(nil), m.data...)}
	for i := 0; i < m.rows; i++ {
		factor := float32(0)
		if i < len(scale) {
			factor = scale[i]
		}
		for k := out.indptr[i]; k < out.indptr[i+1]; k++ {
			out.data[k] *= factor
		}
	}
	return out
}

func (m *csrMatrix) scaleCols(scale []float32) *csrMatrix {
	out := &csrMatrix{rows: m.rows, cols: m.cols, indptr: append([]int(nil), m.indptr...),
		indices: append([]int32(nil), m.indices...), data: append([]float32(nil), m.data...)}
	for k, index := range out.indices {
		factor := float32(0)
		if int(index) < len(scale) {
			factor = scale[index]
		}
		out.data[k] *= factor
	}
	return out
}

func (m *csrMatrix) mulDense(values *denseMatrix) *denseMatrix {
	out := newDenseMatrix(m.rows, values.cols)
	for i := 0; i < m.rows; i++ {
		target := out.row(i)
		for k := m.indptr[i]; k < m.indptr[i+1]; k++ {
			col := int(m.indices[k])
			weight := m.data[k]
			source := values.row(col)
			for j, value := range source {
				target[j] += weight * value
			}
		}
	}
	return out
}

func (m *csrMatrix) transposeMulDense(values *denseMatrix) *denseMatrix {
	out := newDenseMatrix(m.cols, values.cols)
	for i := 0; i < m.rows; i++ {
		source := values.row(i)
		for k := m.indptr[i]; k < m.indptr[i+1]; k++ {
			target := out.row(int(m.indices[k]))
			weight := m.data[k]
			for j, value := range source {
				target[j] += weight * value
			}
		}
	}
	return out
}

func (m *csrMatrix) mulVector(values []float32) []float32 {
	out := make([]float32, m.rows)
	for i := 0; i < m.rows; i++ {
		var sum float32
		for k := m.indptr[i]; k < m.indptr[i+1]; k++ {
			index := int(m.indices[k])
			if index < len(values) {
				sum += m.data[k] * values[index]
			}
		}
		out[i] = sum
	}
	return out
}

type cscMatrix struct {
	cols    int
	colPtr  []int
	indices []int32
	data    []float32
}

func (m *csrMatrix) toCSC() *cscMatrix {
	colPtr := make([]int, m.cols+1)
	for _, index := range m.indices {
		colPtr[int(index)+1]++
	}
	for i := 1; i <= m.cols; i++ {
		colPtr[i] += colPtr[i-1]
	}
	indices := make([]int32, len(m.indices))
	data := make([]float32, len(m.data))
	cursor := append([]int(nil), colPtr...)
	for i := 0; i < m.rows; i++ {
		for k := m.indptr[i]; k < m.indptr[i+1]; k++ {
			col := int(m.indices[k])
			position := cursor[col]
			indices[position] = int32(i)
			data[position] = m.data[k]
			cursor[col]++
		}
	}
	return &cscMatrix{cols: m.cols, colPtr: colPtr, indices: indices, data: data}
}

func (c *cscMatrix) column(col int) ([]int32, []float32) {
	if c == nil || col < 0 || col >= c.cols {
		return nil, nil
	}
	return c.indices[c.colPtr[col]:c.colPtr[col+1]], c.data[c.colPtr[col]:c.colPtr[col+1]]
}
