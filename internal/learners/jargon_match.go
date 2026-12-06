package learners

import (
	"regexp"
	"strings"
)

const (
	MaxJargonReferenceMatches    = 10
	jargonACThreshold            = 8
	jargonReferenceHeader        = "以下释义来自当前上下文中部分词汇的猜测含义，仅作理解聊天语境的参考，不一定为真，需要根据情景理解："
	jargonReferenceDisplayPrefix = "<jargon>"
)

var (
	plannerMessagePrefixRE       = regexp.MustCompile(`(?i)^<message\b[^>]*>\s*`)
	jargonReferenceItemRE        = regexp.MustCompile(`^\s*(?:\d+\.\s*)?(?P<content>.+?)：`)
	jargonReferenceOrderPrefixRE = regexp.MustCompile(`^\s*\d+\.\s*`)
)

// JargonMatch 机械命中结果，对齐 maisaka/jargon_context_matcher._JargonMatch
type JargonMatch struct {
	Content            string
	Meaning            string
	Score              float64
	FirstMessageIndex  int
	JargonCount        int
	HighFrequencyTerm  string
	HighFrequencyRank  int
	HighFrequencyCount int
}

// MatchJargonsForContext 返回当前上下文机械命中的黑话
func MatchJargonsForContext(
	sessionID string,
	messages []ContextMessage,
	candidates []JargonCandidate,
	highFrequency map[string]HighFrequencyTermSummary,
	limit int,
) []JargonMatch {
	if limit < 1 {
		limit = MaxJargonReferenceMatches
	}
	userTexts := OtherUserTexts(messages)
	if len(userTexts) == 0 || len(candidates) == 0 {
		return nil
	}
	if highFrequency == nil {
		highFrequency = map[string]HighFrequencyTermSummary{}
	}

	prepared := make([]preparedJargonCandidate, 0, len(candidates))
	seenKey := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		contentKey := NormalizeMatchText(candidate.Content)
		if contentKey == "" {
			continue
		}
		if _, dup := seenKey[contentKey]; dup {
			continue
		}
		seenKey[contentKey] = struct{}{}
		prepared = append(prepared, preparedJargonCandidate{
			candidate:  candidate,
			contentKey: contentKey,
		})
	}
	if len(prepared) == 0 {
		return nil
	}

	matched := make([]bool, len(prepared))
	matchedCount := 0
	out := make([]JargonMatch, 0, min(len(prepared), limit))
	recordHit := func(idx int, messageIndex int) {
		p := prepared[idx]
		hf := highFrequency[p.contentKey]
		hfRank := hf.Rank
		hfCount := hf.OccurrenceCount
		hitHF := hf.Term != ""
		out = append(out, JargonMatch{
			Content:            p.candidate.Content,
			Meaning:            p.candidate.Meaning,
			Score:              calculateJargonMatchScore(p.candidate.Count, messageIndex, hfRank, hfCount, hitHF),
			FirstMessageIndex:  messageIndex,
			JargonCount:        p.candidate.Count,
			HighFrequencyTerm:  hf.Term,
			HighFrequencyRank:  hfRank,
			HighFrequencyCount: hfCount,
		})
		matchedCount++
	}

	var ac *jargonACAutomaton
	if len(prepared) >= jargonACThreshold {
		patterns := make([]string, len(prepared))
		for i, p := range prepared {
			patterns[i] = p.contentKey
		}
		ac = buildJargonAC(patterns)
	}

	for messageIndex, text := range userTexts {
		if matchedCount == len(prepared) {
			break
		}
		normalizedText := NormalizeMatchText(text)
		if normalizedText == "" {
			continue
		}
		if ac != nil {
			ac.match(normalizedText, matched, func(id int32) {
				recordHit(int(id), messageIndex)
			})
			continue
		}
		for idx, p := range prepared {
			if matched[idx] {
				continue
			}
			if !strings.Contains(normalizedText, p.contentKey) {
				continue
			}
			matched[idx] = true
			recordHit(idx, messageIndex)
		}
	}

	sortJargonMatches(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

type preparedJargonCandidate struct {
	candidate  JargonCandidate
	contentKey string
}

type jargonACState struct {
	edgeStart int32
	edgeEnd   int32
	fail      int32
	outLink   int32
	patternID int32
}

type jargonACAutomaton struct {
	rootNext   [256]int32
	states     []jargonACState
	edgeByte   []byte
	edgeTarget []int32
}

func buildJargonAC(patterns []string) *jargonACAutomaton {
	type buildEdge struct {
		b    byte
		next int32
	}
	type buildNode struct {
		edges     []buildEdge
		patternID int32
	}
	totalBytes := 0
	for _, p := range patterns {
		totalBytes += len(p)
	}
	nodes := make([]buildNode, 1, totalBytes+1)
	nodes[0].patternID = -1
	var rootNext [256]int32
	totalNonRootEdges := 0
	for id, pat := range patterns {
		if pat == "" {
			continue
		}
		b0 := pat[0]
		cur := rootNext[b0]
		if cur == 0 {
			cur = int32(len(nodes))
			nodes = append(nodes, buildNode{patternID: -1})
			rootNext[b0] = cur
		}
		for i := 1; i < len(pat); i++ {
			b := pat[i]
			next := int32(0)
			for _, edge := range nodes[cur].edges {
				if edge.b == b {
					next = edge.next
					break
				}
			}
			if next == 0 {
				next = int32(len(nodes))
				nodes = append(nodes, buildNode{patternID: -1})
				nodes[cur].edges = append(nodes[cur].edges, buildEdge{b: b, next: next})
				totalNonRootEdges++
			}
			cur = next
		}
		if nodes[cur].patternID < 0 {
			nodes[cur].patternID = int32(id)
		}
	}

	ac := &jargonACAutomaton{
		rootNext:   rootNext,
		states:     make([]jargonACState, len(nodes)),
		edgeByte:   make([]byte, 0, totalNonRootEdges),
		edgeTarget: make([]int32, 0, totalNonRootEdges),
	}
	ac.states[0] = jargonACState{outLink: -1, patternID: -1}
	for s := 1; s < len(nodes); s++ {
		edges := nodes[s].edges
		for i := 1; i < len(edges); i++ {
			key := edges[i]
			j := i - 1
			for j >= 0 && edges[j].b > key.b {
				edges[j+1] = edges[j]
				j--
			}
			edges[j+1] = key
		}
		start := int32(len(ac.edgeByte))
		for _, edge := range edges {
			ac.edgeByte = append(ac.edgeByte, edge.b)
			ac.edgeTarget = append(ac.edgeTarget, edge.next)
		}
		ac.states[s] = jargonACState{
			edgeStart: start,
			edgeEnd:   int32(len(ac.edgeByte)),
			outLink:   -1,
			patternID: nodes[s].patternID,
		}
	}

	queue := make([]int32, 0, len(ac.states))
	for b := 0; b < 256; b++ {
		if next := ac.rootNext[b]; next > 0 {
			queue = append(queue, next)
		}
	}
	for head := 0; head < len(queue); head++ {
		u := queue[head]
		st := ac.states[u]
		for e := st.edgeStart; e < st.edgeEnd; e++ {
			b := ac.edgeByte[e]
			v := ac.edgeTarget[e]
			f := st.fail
			for f != 0 {
				if next := ac.transition(f, b); next > 0 {
					f = next
					break
				}
				f = ac.states[f].fail
			}
			if f == 0 {
				f = ac.rootNext[b]
			}
			ac.states[v].fail = f
			if ac.states[f].patternID >= 0 {
				ac.states[v].outLink = f
			} else {
				ac.states[v].outLink = ac.states[f].outLink
			}
			queue = append(queue, v)
		}
	}
	return ac
}

func (a *jargonACAutomaton) transition(state int32, b byte) int32 {
	st := a.states[state]
	start, end := st.edgeStart, st.edgeEnd
	if end-start <= 8 {
		for i := start; i < end; i++ {
			if a.edgeByte[i] == b {
				return a.edgeTarget[i]
			}
		}
		return -1
	}
	lo, hi := start, end-1
	for lo <= hi {
		mid := int32(uint32(lo+hi) >> 1)
		mb := a.edgeByte[mid]
		if mb == b {
			return a.edgeTarget[mid]
		}
		if mb < b {
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return -1
}

func (a *jargonACAutomaton) match(text string, matched []bool, onMatch func(patternID int32)) {
	state := int32(0)
	for i := 0; i < len(text); i++ {
		b := text[i]
		for state != 0 {
			if next := a.transition(state, b); next > 0 {
				state = next
				break
			}
			state = a.states[state].fail
		}
		if state == 0 {
			state = a.rootNext[b]
		}
		if state == 0 {
			continue
		}
		if id := a.states[state].patternID; id >= 0 && !matched[id] {
			matched[id] = true
			onMatch(id)
		}
		for out := a.states[state].outLink; out >= 0; out = a.states[out].outLink {
			id := a.states[out].patternID
			if matched[id] {
				break
			}
			matched[id] = true
			onMatch(id)
		}
	}
}

func sortJargonMatches(matches []JargonMatch) {
	// 简单插入排序，条目数通常很小
	for i := 1; i < len(matches); i++ {
		j := i
		for j > 0 && jargonMatchLess(matches[j], matches[j-1]) {
			matches[j], matches[j-1] = matches[j-1], matches[j]
			j--
		}
	}
}

func jargonMatchLess(a, b JargonMatch) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	if a.FirstMessageIndex != b.FirstMessageIndex {
		return a.FirstMessageIndex < b.FirstMessageIndex
	}
	if len(a.Content) != len(b.Content) {
		return len(a.Content) > len(b.Content)
	}
	return a.Content < b.Content
}

func calculateJargonMatchScore(candidateCount, firstMessageIndex, hfRank, hfCount int, hitHF bool) float64 {
	var hfScore float64
	if hitHF {
		hfScore = 1000.0 + float64(hfCount)*2.0
		if hfRank > 0 {
			hfScore += max(0.0, 100.0-float64(hfRank))
		}
	}
	return float64(candidateCount) + hfScore - float64(firstMessageIndex)*0.01
}

// NormalizeMatchText 对齐 _normalize_match_text
func NormalizeMatchText(text string) string {
	return strings.TrimSpace(strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(text)), " ")))
}

// IsJargonReferenceText 判断文本是否为已注入的黑话参考消息
func IsJargonReferenceText(content string) bool {
	text := plannerMessagePrefixRE.ReplaceAllString(strings.TrimSpace(content), "")
	text = strings.TrimLeft(text, " \t")
	return strings.HasPrefix(text, jargonReferenceDisplayPrefix) || strings.HasPrefix(text, jargonReferenceHeader)
}

// BuildJargonReferenceBody 构造注入 Maisaka 的黑话参考正文
func BuildJargonReferenceBody(matches []JargonMatch) string {
	if len(matches) == 0 {
		return ""
	}
	lines := []string{jargonReferenceHeader}
	for _, match := range matches {
		lines = append(lines, match.Content+"："+match.Meaning)
	}
	return strings.Join(lines, "\n")
}

// ExtractJargonReferenceContents 从已有参考正文中提取词条
func ExtractJargonReferenceContents(content string) []string {
	var contents []string
	for _, line := range strings.Split(content, "\n") {
		if strings.TrimSpace(line) == jargonReferenceHeader {
			continue
		}
		if term := extractJargonReferenceContentFromLine(line); term != "" {
			contents = append(contents, term)
		}
	}
	return contents
}

func extractJargonReferenceContentFromLine(line string) string {
	normalized := jargonReferenceOrderPrefixRE.ReplaceAllString(strings.TrimSpace(line), "")
	m := jargonReferenceItemRE.FindStringSubmatch(normalized)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(m[1])
}
