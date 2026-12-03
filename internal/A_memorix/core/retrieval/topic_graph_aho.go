package retrieval

type ahoNode struct {
	children map[byte]int
	fail     int
	outputs  []int
}

type topicAhoCorasick struct {
	nodes    []ahoNode
	patterns []string
}

func newTopicAhoCorasick() *topicAhoCorasick {
	return &topicAhoCorasick{nodes: []ahoNode{{children: map[byte]int{}}}}
}

func (a *topicAhoCorasick) addPattern(pattern string) int {
	state := 0
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		next, ok := a.nodes[state].children[ch]
		if !ok {
			next = len(a.nodes)
			a.nodes = append(a.nodes, ahoNode{children: map[byte]int{}})
			a.nodes[state].children[ch] = next
		}
		state = next
	}
	index := len(a.patterns)
	a.patterns = append(a.patterns, pattern)
	a.nodes[state].outputs = append(a.nodes[state].outputs, index)
	return index
}

func (a *topicAhoCorasick) build() {
	queue := make([]int, 0, len(a.nodes))
	for _, child := range a.nodes[0].children {
		queue = append(queue, child)
	}
	for head := 0; head < len(queue); head++ {
		state := queue[head]
		for ch, child := range a.nodes[state].children {
			fail := a.nodes[state].fail
			for fail != 0 {
				if next, ok := a.nodes[fail].children[ch]; ok {
					fail = next
					break
				}
				fail = a.nodes[fail].fail
			}
			if fail == 0 {
				if next, ok := a.nodes[0].children[ch]; ok && next != child {
					fail = next
				}
			}
			a.nodes[child].fail = fail
			a.nodes[child].outputs = append(a.nodes[child].outputs, a.nodes[fail].outputs...)
			queue = append(queue, child)
		}
	}
}

func (a *topicAhoCorasick) find(text string) map[string]int {
	counts := make(map[string]int)
	if a == nil || len(a.patterns) == 0 {
		return counts
	}
	state := 0
	for i := 0; i < len(text); i++ {
		ch := text[i]
		for state != 0 {
			if _, ok := a.nodes[state].children[ch]; ok {
				break
			}
			state = a.nodes[state].fail
		}
		if next, ok := a.nodes[state].children[ch]; ok {
			state = next
		} else {
			state = 0
		}
		for _, index := range a.nodes[state].outputs {
			counts[a.patterns[index]]++
		}
	}
	return counts
}
