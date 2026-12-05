//go:build amd64

package storage

import "github.com/klauspost/cpuid/v2"

var hasAVX2FMA = cpuid.CPU.Supports(cpuid.AVX2, cpuid.FMA3)

//go:noescape
func dotFloat32AVX2(a, b *float32, n int) float32

//go:noescape
func normSqFloat32AVX2(a *float32, n int) float32

//go:noescape
func dotFloat32Batch4AVX2(row, q0, q1, q2, q3 *float32, n int, out *float32)

//go:noescape
func axpyFloat32AVX2(dst, src *float32, alpha float32, n int)

func dotFloat32Fast(a, b []float32) float32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n == 0 {
		return 0
	}
	if hasAVX2FMA {
		return dotFloat32AVX2(&a[0], &b[0], n)
	}
	return dotFloat32Unrolled(a, b)
}

func normSqFloat32Fast(a []float32) float32 {
	n := len(a)
	if n == 0 {
		return 0
	}
	if hasAVX2FMA {
		return normSqFloat32AVX2(&a[0], n)
	}
	return normSqFloat32Unrolled(a)
}

func dotFloat32Batch4Fast(row, q0, q1, q2, q3 []float32, out *[4]float32) {
	n := len(row)
	if n == 0 {
		out[0], out[1], out[2], out[3] = 0, 0, 0, 0
		return
	}
	if hasAVX2FMA {
		dotFloat32Batch4AVX2(&row[0], &q0[0], &q1[0], &q2[0], &q3[0], n, &out[0])
		return
	}
	dotFloat32Batch4Unrolled(row, q0, q1, q2, q3, out)
}

func axpyFloat32Fast(dst, src []float32, alpha float32) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	if n == 0 || alpha == 0 {
		return
	}
	if hasAVX2FMA {
		axpyFloat32AVX2(&dst[0], &src[0], alpha, n)
		return
	}
	axpyFloat32Unrolled(dst, src, alpha)
}
