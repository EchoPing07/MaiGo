// Package jiebacut 是 MaiBot 依赖的 jieba 精确模式分词在 Go 侧的移植
//
// Python 对照：jieba/__init__.py 的 cut(cut_all=False, HMM=True) 路径
//   - re_han_default  : ([\u4E00-\u9FD5a-zA-Z0-9+#&._%-]+)
//   - re_skip_default : (\r\n|\s)
//   - get_DAG / calc / __cut_DAG 逐行对应
//   - DefaultDictionary 对应模块级 dt=Tokenizer()
//   - HMM 未登录词切分见 finalseg.go（懒加载发射概率表，分块正则对齐 Python jieba.finalseg）
package jiebacut

import (
	"bufio"
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed data/jieba_dict.txt.gz
var defaultDictionaryGz []byte

const pyWhitespace = `\x{0020}\t\n\v\f\r\x{001C}-\x{001F}\x{0085}\x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`

var (
	reHanDefault  = regexp.MustCompile(`([\x{4E00}-\x{9FD5}a-zA-Z0-9+#&._%-]+)`)
	reSkipDefault = regexp.MustCompile(`(\r\n|[` + pyWhitespace + `])`)
)

// Dictionary 对应 jieba.Tokenizer 的 FREQ 与 total
//
// 基础词表只读共享，mu 保护用户词条及总词频。
type Dictionary struct {
	base     packedDictionary
	mu       sync.RWMutex
	user     map[string]float64
	total    float64
	logTotal float64
}

type packedDictionary struct {
	words              string
	ends               []uint32
	frequencies        []float64
	integerFrequencies []uint32
	logFreq            []float64
	first              [257]uint32
	second             [1<<16 + 1]uint32
}

const (
	dictLookupMiss   uint8 = 0
	dictLookupPrefix uint8 = 1
	dictLookupWord   uint8 = 2
)

func (d *packedDictionary) lookup(word string) (uint32, uint8) {
	if word == "" {
		return 0, dictLookupMiss
	}
	lo, end := d.first[word[0]], d.first[int(word[0])+1]
	if len(word) > 1 {
		bucket := int(word[0])<<8 | int(word[1])
		lo, end = d.second[bucket], d.second[bucket+1]
	}
	hi := end
	words := d.words
	ends := d.ends
	for lo < hi {
		mid := lo + (hi-lo)>>1
		if words[ends[mid]:ends[mid+1]] < word {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == end {
		return 0, dictLookupMiss
	}
	candidate := words[ends[lo]:ends[lo+1]]
	if candidate == word {
		return lo, dictLookupWord
	}
	if strings.HasPrefix(candidate, word) && utf8.ValidString(word) {
		return 0, dictLookupPrefix
	}
	return 0, dictLookupMiss
}

func (d *packedDictionary) frequency(word string) (float64, bool) {
	idx, state := d.lookup(word)
	switch state {
	case dictLookupWord:
		if d.integerFrequencies != nil {
			return float64(d.integerFrequencies[idx]), true
		}
		return d.frequencies[idx], true
	case dictLookupPrefix:
		return 0, true
	default:
		return 0, false
	}
}

func (d *packedDictionary) logFrequency(word string) (float64, bool, bool) {
	idx, state := d.lookup(word)
	switch state {
	case dictLookupWord:
		lf := d.logFreq[idx]
		if math.IsInf(lf, -1) {
			return 0, false, true
		}
		return lf, true, true
	case dictLookupPrefix:
		return 0, false, true
	default:
		return 0, false, false
	}
}

func (d *Dictionary) frequencyLocked(word string) (float64, bool) {
	if len(d.user) > 0 {
		if frequency, ok := d.user[word]; ok {
			return frequency, true
		}
	}
	return d.base.frequency(word)
}

func (d *Dictionary) logFrequencyLocked(word string) (float64, bool, bool) {
	if len(d.user) > 0 {
		if frequency, ok := d.user[word]; ok {
			if frequency > 0 {
				return math.Log(frequency), true, true
			}
			return 0, false, true
		}
	}
	return d.base.logFrequency(word)
}

// NewDictionary 从 jieba dict.txt 结构（每行 词语 频次 [词性]）加载词典
func NewDictionary(r io.Reader) (*Dictionary, error) {
	d := &Dictionary{}
	frequencies := make(map[string]float64)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 1024*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		freq, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			return nil, err
		}
		word := fields[0]
		if word == "" || freq <= 0 {
			continue
		}
		frequencies[word] += freq
		d.total += freq
		// UTF-8 异常词条的前缀按解码后的字符匹配。
		if !utf8.ValidString(word) {
			runes := []rune(word)
			for i := 1; i < len(runes); i++ {
				prefix := string(runes[:i])
				if _, ok := frequencies[prefix]; !ok {
					frequencies[prefix] = 0
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if d.total <= 0 {
		return nil, io.ErrUnexpectedEOF
	}
	words := make([]string, 0, len(frequencies))
	bytesNeeded := uint64(0)
	for word := range frequencies {
		words = append(words, word)
		bytesNeeded += uint64(len(word))
	}
	if bytesNeeded > math.MaxUint32 || bytesNeeded > uint64(math.MaxInt) {
		return nil, fmt.Errorf("jieba 词表过大")
	}
	slices.Sort(words)
	integerFrequencies := true
	for _, word := range words {
		frequency := frequencies[word]
		if frequency > math.MaxUint32 || math.Trunc(frequency) != frequency {
			integerFrequencies = false
			break
		}
	}
	var packed strings.Builder
	packed.Grow(int(bytesNeeded))
	d.base.ends = make([]uint32, len(words)+1)
	d.base.logFreq = make([]float64, len(words))
	if integerFrequencies {
		d.base.integerFrequencies = make([]uint32, len(words))
	} else {
		d.base.frequencies = make([]float64, len(words))
	}
	for i, word := range words {
		freq := frequencies[word]
		packed.WriteString(word)
		d.base.ends[i+1] = uint32(packed.Len())
		if integerFrequencies {
			d.base.integerFrequencies[i] = uint32(freq)
		} else {
			d.base.frequencies[i] = freq
		}
		if freq > 0 {
			d.base.logFreq[i] = math.Log(freq)
		} else {
			d.base.logFreq[i] = math.Inf(-1)
		}
		d.base.first[int(word[0])+1]++
		bucket := int(word[0]) << 8
		if len(word) > 1 {
			bucket |= int(word[1])
		}
		d.base.second[bucket+1]++
	}
	for i := 1; i < len(d.base.first); i++ {
		d.base.first[i] += d.base.first[i-1]
	}
	for i := 1; i < len(d.base.second); i++ {
		d.base.second[i] += d.base.second[i-1]
	}
	d.base.words = packed.String()
	d.logTotal = math.Log(d.total)
	return d, nil
}

var (
	defaultDictionaryOnce sync.Once
	defaultDictionary     *Dictionary
	defaultDictionaryErr  error
)

// DefaultDictionary 返回进程级共享词典，对应 Python jieba.dt
//
// LoadUserDict / AddWord 会写入该单例，影响全局切词；Dictionary.mu 保护并发读写。
func DefaultDictionary() (*Dictionary, error) {
	defaultDictionaryOnce.Do(func() {
		reader, err := gzip.NewReader(bytes.NewReader(defaultDictionaryGz))
		if err != nil {
			defaultDictionaryErr = fmt.Errorf("解压 jieba 词典失败: %w", err)
			return
		}
		defer reader.Close()
		defaultDictionary, defaultDictionaryErr = NewDictionary(reader)
		if defaultDictionaryErr != nil {
			defaultDictionaryErr = fmt.Errorf("加载 jieba 词典失败: %w", defaultDictionaryErr)
		}
	})
	return defaultDictionary, defaultDictionaryErr
}

// Frequency 返回词频与是否存在（前缀词频为 0）
func (d *Dictionary) Frequency(word string) (float64, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.frequencyLocked(word)
}

// Total 返回词频总和
func (d *Dictionary) Total() float64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.total
}

// AddWord 向词典加入一个词；对应 jieba.Tokenizer.add_word
//
// freq 为 nil 时按 suggest_freq 推算，保证该词能被切出。加入词后补齐所有前缀
// 的 0 频次，供 get_DAG 向前探词——这与 gen_pfdict 的处理一致，缺了会导致
// 新词的前缀断链，DAG 找不到该词。
func (d *Dictionary) AddWord(word string, freq *float64) error {
	word = strings.TrimSpace(word)
	if word == "" {
		return fmt.Errorf("用户词典词条为空")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.user == nil {
		d.user = make(map[string]float64)
	}

	value := 0.0
	if freq != nil {
		value = *freq
	} else {
		value = d.suggestFreqLocked(word)
	}
	d.user[word] = value
	d.total += value
	prefixSource := word
	if !utf8.ValidString(word) {
		prefixSource = string([]rune(word))
	}
	for i := range prefixSource {
		if i == 0 {
			continue
		}
		prefix := prefixSource[:i]
		if _, ok := d.frequencyLocked(prefix); !ok {
			d.user[prefix] = 0
		}
	}
	if d.total > 0 {
		d.logTotal = math.Log(d.total)
	}
	return nil
}

// suggestFreqLocked 推算让该词整体切出的最小频次；对应 jieba.suggest_freq(word, False)
//
// 调用方必须已持有写锁。
func (d *Dictionary) suggestFreqLocked(word string) float64 {
	ftotal := d.total
	freq := 1.0
	for _, seg := range d.cutLocked(word) {
		segFreq, ok := d.frequencyLocked(seg)
		if !ok || segFreq == 0 {
			segFreq = 1
		}
		freq *= segFreq / ftotal
	}
	computed := float64(int(freq*d.total) + 1)
	if existing, ok := d.frequencyLocked(word); ok && existing > computed {
		return existing
	}
	return computed
}

// Cut 精确模式分词；对应 jieba.cut(cut_all=False, HMM=True)
func (d *Dictionary) Cut(sentence string) []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.cutLocked(sentence)
}

// cutLocked 分词实现体，调用方负责持锁
func (d *Dictionary) cutLocked(sentence string) []string {
	if sentence == "" {
		return nil
	}
	var out []string
	for idx, block := range splitKeepingSeparators(reHanDefault, sentence) {
		if block == "" {
			continue
		}
		if idx%2 == 1 {
			out = append(out, d.cutDAG(block)...)
			continue
		}
		for subIdx, sub := range splitKeepingSeparators(reSkipDefault, block) {
			if sub == "" {
				continue
			}
			if subIdx%2 == 1 {
				out = append(out, sub)
				continue
			}
			for _, r := range sub {
				out = append(out, string(r))
			}
		}
	}
	return out
}

// CutForSearch 搜索模式分词；对应 jieba.cut_for_search(HMM=True)
// 先按精确模式切分，再对长词补充存在的二字词与三字词，最后输出原词
func (d *Dictionary) CutForSearch(sentence string) []string {
	return d.cutForSearch(sentence, true)
}

// cutForSearch 内部实现；tokenize 表示是否对结果做小写与去空白处理
func (d *Dictionary) cutForSearch(sentence string, tokenize bool) []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	words := d.cutLocked(sentence)
	out := make([]string, 0, len(words)*2)
	for _, word := range words {
		runes := []rune(word)
		if len(runes) > 2 {
			for i := 0; i < len(runes)-1; i++ {
				gram := string(runes[i : i+2])
				if freq, ok := d.frequencyLocked(gram); ok && freq > 0 {
					out = append(out, gram)
				}
			}
		}
		if len(runes) > 3 {
			for i := 0; i < len(runes)-2; i++ {
				gram := string(runes[i : i+3])
				if freq, ok := d.frequencyLocked(gram); ok && freq > 0 {
					out = append(out, gram)
				}
			}
		}
		out = append(out, word)
	}
	return out
}

// splitKeepingSeparators 等价 Python re.split(pattern_with_group, s)
func splitKeepingSeparators(re *regexp.Regexp, s string) []string {
	matches := re.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return []string{s}
	}
	out := make([]string, 0, len(matches)*2+1)
	last := 0
	for _, m := range matches {
		out = append(out, s[last:m[0]])
		out = append(out, s[m[0]:m[1]])
		last = m[1]
	}
	out = append(out, s[last:])
	return out
}

type dagRoute struct {
	frequency float64
	index     int
}

// cutDAG 对应 jieba __cut_DAG（含 HMM 未登录词处理）
func (d *Dictionary) cutDAG(sentence string) []string {
	runes := []rune(sentence)
	n := len(runes)
	offsets := make([]int, 0, n+1)
	for i := range sentence {
		offsets = append(offsets, i)
	}
	offsets = append(offsets, len(sentence))
	routes := make([]dagRoute, n+1)
	for idx := n - 1; idx >= 0; idx-- {
		best := dagRoute{frequency: math.Inf(-1), index: idx}
		for x := idx; x < n; x++ {
			frag := sentence[offsets[idx]:offsets[x+1]]
			logFreq, hasFreq, ok := d.logFrequencyLocked(frag)
			if !ok {
				break
			}
			if !hasFreq {
				continue
			}
			score := logFreq - d.logTotal + routes[x+1].frequency
			if score > best.frequency || (score == best.frequency && x > best.index) {
				best = dagRoute{frequency: score, index: x}
			}
		}
		if math.IsInf(best.frequency, -1) {
			best = dagRoute{frequency: 0, index: idx}
		}
		routes[idx] = best
	}

	var out []string
	var buf []rune
	for x := 0; x < n; {
		y := routes[x].index + 1
		frag := runes[x:y]
		if y-x == 1 {
			buf = append(buf, frag...)
		} else {
			if len(buf) > 0 {
				out = append(out, d.flushBuffer(buf)...)
				buf = nil
			}
			out = append(out, string(frag))
		}
		x = y
	}
	if len(buf) > 0 {
		out = append(out, d.flushBuffer(buf)...)
	}
	return out
}

// flushBuffer 对应 jieba __cut_DAG 中对单字缓冲区的 HMM 处理
func (d *Dictionary) flushBuffer(buf []rune) []string {
	if len(buf) == 1 {
		return []string{string(buf)}
	}
	word := string(buf)
	if freq, ok := d.frequencyLocked(word); !ok || freq == 0 {
		return finalsegCut(word)
	}
	out := make([]string, len(buf))
	for i, r := range buf {
		out[i] = string(r)
	}
	return out
}

// finalsegHan / finalsegSkip 对齐 Python jieba.finalseg 的分块正则
var (
	finalsegHan  = regexp.MustCompile(`([\x{4E00}-\x{9FD5}]+)`)
	finalsegSkip = regexp.MustCompile(`([a-zA-Z0-9]+(?:\.[0-9]+)?%?)`)
)

// finalsegCut 等价 Python jieba.finalseg.cut(sentence)
//
// Python 对非汉字段只做 re_skip 切分、原样输出每一段（不再逐字拆开），
// 所以 "%-." 这种片段会整体保留。
func finalsegCut(sentence string) []string {
	var out []string
	for idx, block := range splitKeepingSeparators(finalsegHan, sentence) {
		if block == "" {
			continue
		}
		if idx%2 == 1 {
			out = finalsegCutHan(block, out)
			continue
		}
		for _, piece := range splitKeepingSeparators(finalsegSkip, block) {
			if piece != "" {
				out = append(out, piece)
			}
		}
	}
	return out
}
