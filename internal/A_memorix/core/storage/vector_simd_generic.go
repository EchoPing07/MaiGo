//go:build !amd64

package storage

func dotFloat32Fast(a, b []float32) float32 {
	return dotFloat32Unrolled(a, b)
}

func normSqFloat32Fast(a []float32) float32 {
	return normSqFloat32Unrolled(a)
}

func dotFloat32Batch4Fast(row, q0, q1, q2, q3 []float32, out *[4]float32) {
	dotFloat32Batch4Unrolled(row, q0, q1, q2, q3, out)
}

func axpyFloat32Fast(dst, src []float32, alpha float32) {
	axpyFloat32Unrolled(dst, src, alpha)
}
