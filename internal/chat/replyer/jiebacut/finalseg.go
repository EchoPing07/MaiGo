package jiebacut

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/binary"
	"io"
	"math"
	"sort"
	"sync"
)

//go:embed data/finalseg_emit.bin.gz
var finalsegEmitGz []byte

const (
	hmmB = 0
	hmmE = 1
	hmmM = 2
	hmmS = 3

	hmmMinFloat = -3.14e100
)

var (
	hmmProbStart = [4]float64{
		hmmB: -0.26268660809250016,
		hmmE: -3.14e+100,
		hmmM: -3.14e+100,
		hmmS: -1.4652633398537678,
	}
	hmmPrevStatus = [4][2]int{
		hmmB: {hmmE, hmmS},
		hmmE: {hmmB, hmmM},
		hmmM: {hmmM, hmmB},
		hmmS: {hmmS, hmmE},
	}
	hmmProbTrans = [4][4]float64{
		hmmB: {hmmMinFloat, -0.510825623765990, -0.916290731874155, hmmMinFloat},
		hmmE: {-0.5897149736854513, hmmMinFloat, hmmMinFloat, -0.8085250474669937},
		hmmM: {hmmMinFloat, -0.33344856811948514, -1.2603623820268226, hmmMinFloat},
		hmmS: {-0.7211965654669841, hmmMinFloat, hmmMinFloat, -0.6658631448798212},
	}
)

type emitStateTable struct {
	runes []uint32
	probs []float64
}

func (t *emitStateTable) lookup(r rune) float64 {
	target := uint32(r)
	idx := sort.Search(len(t.runes), func(i int) bool { return t.runes[i] >= target })
	if idx < len(t.runes) && t.runes[idx] == target {
		return t.probs[idx]
	}
	return hmmMinFloat
}

var (
	hmmEmitOnce  sync.Once
	hmmEmitTable [4]emitStateTable
)

func loadHMMEmitTable() *[4]emitStateTable {
	hmmEmitOnce.Do(func() {
		reader, err := gzip.NewReader(bytes.NewReader(finalsegEmitGz))
		if err != nil {
			panic("解压 finalseg HMM 发射概率表失败: " + err.Error())
		}
		defer reader.Close()
		raw, err := io.ReadAll(reader)
		if err != nil {
			panic("读取 finalseg HMM 发射概率表失败: " + err.Error())
		}
		offset := 0
		for state := 0; state < 4; state++ {
			count := int(binary.LittleEndian.Uint32(raw[offset : offset+4]))
			offset += 4
			runes := make([]uint32, count)
			for i := 0; i < count; i++ {
				runes[i] = binary.LittleEndian.Uint32(raw[offset : offset+4])
				offset += 4
			}
			probs := make([]float64, count)
			for i := 0; i < count; i++ {
				probs[i] = math.Float64frombits(binary.LittleEndian.Uint64(raw[offset : offset+8]))
				offset += 8
			}
			hmmEmitTable[state] = emitStateTable{runes: runes, probs: probs}
		}
	})
	return &hmmEmitTable
}

// finalsegCutHan 对纯汉字片段执行 jieba finalseg Viterbi HMM 切分
func finalsegCutHan(block string, out []string) []string {
	runes := []rune(block)
	n := len(runes)
	if n == 0 {
		return out
	}
	emit := loadHMMEmitTable()

	var prev [4]float64
	back := make([][4]uint8, n)
	for s := 0; s < 4; s++ {
		prev[s] = emit[s].lookup(runes[0]) + hmmProbStart[s]
	}

	for t := 1; t < n; t++ {
		var curr [4]float64
		r := runes[t]
		for y := 0; y < 4; y++ {
			emP := emit[y].lookup(r)
			cand := hmmPrevStatus[y]
			y0, y1 := cand[0], cand[1]
			p0 := prev[y0] + hmmProbTrans[y0][y] + emP
			p1 := prev[y1] + hmmProbTrans[y1][y] + emP
			bestState := y0
			bestProb := p0
			if p1 > bestProb || (p1 == bestProb && y1 > bestState) {
				bestState = y1
				bestProb = p1
			}
			curr[y] = bestProb
			back[t][y] = uint8(bestState)
		}
		prev = curr
	}

	bestEnd := hmmE
	if prev[hmmS] >= prev[hmmE] {
		bestEnd = hmmS
	}

	posList := make([]uint8, n)
	cur := uint8(bestEnd)
	for t := n - 1; t >= 0; t-- {
		posList[t] = cur
		cur = back[t][cur]
	}

	begin, next := 0, 0
	for i, char := range runes {
		switch posList[i] {
		case hmmB:
			begin = i
		case hmmE:
			out = append(out, string(runes[begin:i+1]))
			next = i + 1
		case hmmS:
			out = append(out, string(char))
			next = i + 1
		}
	}
	if next < n {
		out = append(out, string(runes[next:]))
	}
	return out
}
