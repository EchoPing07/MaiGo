package storage

import "math"

// f16ToF32LUT 预计算全部 65536 种 IEEE-754 float16 位模式对应的 float32 值，
// 消除扫描历史 float16 向量文件时的逐元素位运算分支开销。
var f16ToF32LUT = func() [65536]float32 {
	var table [65536]float32
	for bits := 0; bits < 65536; bits++ {
		table[bits] = float16ToFloat32(uint16(bits))
	}
	return table
}()

func decodeFloat16Into(dst []float32, raw []byte) {
	n := len(dst)
	if len(raw) < n*2 {
		n = len(raw) / 2
	}
	i := 0
	for ; i+3 < n; i += 4 {
		o := i * 2
		dst[i] = f16ToF32LUT[uint16(raw[o])|uint16(raw[o+1])<<8]
		dst[i+1] = f16ToF32LUT[uint16(raw[o+2])|uint16(raw[o+3])<<8]
		dst[i+2] = f16ToF32LUT[uint16(raw[o+4])|uint16(raw[o+5])<<8]
		dst[i+3] = f16ToF32LUT[uint16(raw[o+6])|uint16(raw[o+7])<<8]
	}
	for ; i < n; i++ {
		o := i * 2
		dst[i] = f16ToF32LUT[uint16(raw[o])|uint16(raw[o+1])<<8]
	}
}

func dotFloat32Unrolled(a, b []float32) float32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+7 < n; i += 8 {
		s0 += a[i]*b[i] + a[i+4]*b[i+4]
		s1 += a[i+1]*b[i+1] + a[i+5]*b[i+5]
		s2 += a[i+2]*b[i+2] + a[i+6]*b[i+6]
		s3 += a[i+3]*b[i+3] + a[i+7]*b[i+7]
	}
	for ; i < n; i++ {
		s0 += a[i] * b[i]
	}
	return (s0 + s1) + (s2 + s3)
}

func normSqFloat32Unrolled(a []float32) float32 {
	n := len(a)
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+7 < n; i += 8 {
		a0, a1, a2, a3 := a[i], a[i+1], a[i+2], a[i+3]
		a4, a5, a6, a7 := a[i+4], a[i+5], a[i+6], a[i+7]
		s0 += a0*a0 + a4*a4
		s1 += a1*a1 + a5*a5
		s2 += a2*a2 + a6*a6
		s3 += a3*a3 + a7*a7
	}
	for ; i < n; i++ {
		v := a[i]
		s0 += v * v
	}
	return (s0 + s1) + (s2 + s3)
}

func dotFloat32Batch4Unrolled(row, q0, q1, q2, q3 []float32, out *[4]float32) {
	n := len(row)
	var a0, a1, b0, b1, c0, c1, d0, d1 float32
	i := 0
	for ; i+3 < n; i += 4 {
		r0, r1, r2, r3 := row[i], row[i+1], row[i+2], row[i+3]
		a0 += r0*q0[i] + r1*q0[i+1]
		a1 += r2*q0[i+2] + r3*q0[i+3]
		b0 += r0*q1[i] + r1*q1[i+1]
		b1 += r2*q1[i+2] + r3*q1[i+3]
		c0 += r0*q2[i] + r1*q2[i+1]
		c1 += r2*q2[i+2] + r3*q2[i+3]
		d0 += r0*q3[i] + r1*q3[i+1]
		d1 += r2*q3[i+2] + r3*q3[i+3]
	}
	for ; i < n; i++ {
		r := row[i]
		a0 += r * q0[i]
		b0 += r * q1[i]
		c0 += r * q2[i]
		d0 += r * q3[i]
	}
	out[0] = a0 + a1
	out[1] = b0 + b1
	out[2] = c0 + c1
	out[3] = d0 + d1
}

func axpyFloat32Unrolled(dst, src []float32, alpha float32) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	i := 0
	for ; i+3 < n; i += 4 {
		dst[i] += alpha * src[i]
		dst[i+1] += alpha * src[i+1]
		dst[i+2] += alpha * src[i+2]
		dst[i+3] += alpha * src[i+3]
	}
	for ; i < n; i++ {
		dst[i] += alpha * src[i]
	}
}

// DotFloat32 计算两个 float32 向量的内积（amd64 支持 AVX2+FMA 加速）
func DotFloat32(a, b []float32) float32 { return dotFloat32Fast(a, b) }

// DotFloat32Batch4 单次读取 row 并同时计算与 4 条查询向量的内积
func DotFloat32Batch4(row, q0, q1, q2, q3 []float32, out *[4]float32) {
	dotFloat32Batch4Fast(row, q0, q1, q2, q3, out)
}

// AxpyFloat32 执行 dst[i] += alpha * src[i]（amd64 支持 AVX2+FMA 加速）
func AxpyFloat32(dst, src []float32, alpha float32) { axpyFloat32Fast(dst, src, alpha) }

func computeInvNorm(row []float32) float32 {
	normSq := float64(normSqFloat32Fast(row))
	if normSq <= 0 || math.IsNaN(normSq) || math.IsInf(normSq, 0) {
		return 0
	}
	if math.Abs(normSq-1.0) <= 1e-6 {
		return 1
	}
	return float32(1.0 / math.Sqrt(normSq))
}
