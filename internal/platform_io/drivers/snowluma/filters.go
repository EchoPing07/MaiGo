package snowluma

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
	"go.uber.org/zap"
)

// MessageFilters 过滤发送者与处理后的消息正文。
type MessageFilters struct {
	banUsers          map[string]struct{}
	regexEnabled      bool
	regexMode         string
	regexPatterns     []*regexp2.Regexp
	ignoreSelfMessage bool
}

func NewMessageFilters(settings Settings) *MessageFilters {
	f := &MessageFilters{
		banUsers:          map[string]struct{}{},
		regexEnabled:      settings.Filters.RegexFilterEnabled,
		regexMode:         settings.Filters.RegexFilterMode,
		ignoreSelfMessage: settings.Debug.IgnoreSelfMessage,
	}
	for _, id := range settings.Filters.BanUserID {
		if text := strings.TrimSpace(id); text != "" {
			f.banUsers[text] = struct{}{}
		}
	}
	for _, pattern := range settings.Filters.RegexFilterPatterns {
		compiled, err := regexp2.Compile(pythonPattern(pattern), regexp2.None)
		if err != nil {
			zap.L().Warn("忽略无效 OneBot 正则过滤规则", zap.String("pattern", pattern), zap.Error(err))
			continue
		}
		compiled.MatchTimeout = 50 * time.Millisecond
		f.regexPatterns = append(f.regexPatterns, compiled)
	}
	return f
}

type pythonFlagFrame struct {
	ascii   bool
	verbose bool
}

func pythonPattern(pattern string) string {
	return rewritePossessiveQuantifiers(preprocessPythonFlagsAndEscapes(pattern))
}

func preprocessPythonFlagsAndEscapes(pattern string) string {
	var result strings.Builder
	stack := []pythonFlagFrame{{}}
	inClass := false
	classAtStart := false

	for i := 0; i < len(pattern); {
		cur := &stack[len(stack)-1]
		if inClass {
			if pattern[i] == '\\' && i+1 < len(pattern) {
				esc := pattern[i : i+2]
				if cur.ascii {
					if expanded, ok := expandASCIIInClass(esc[1]); ok {
						result.WriteString(expanded)
						i += 2
						classAtStart = false
						continue
					}
				}
				result.WriteString(esc)
				i += 2
				classAtStart = false
				continue
			}
			if pattern[i] == '^' && classAtStart {
				result.WriteByte('^')
				i++
				continue
			}
			if pattern[i] == ']' && !classAtStart {
				result.WriteByte(']')
				inClass = false
				i++
				continue
			}
			result.WriteByte(pattern[i])
			i++
			classAtStart = false
			continue
		}

		if cur.verbose && pattern[i] == '#' {
			end := strings.IndexByte(pattern[i:], '\n')
			if end < 0 {
				result.WriteString(pattern[i:])
				i = len(pattern)
			} else {
				result.WriteString(pattern[i : i+end+1])
				i += end + 1
			}
			continue
		}

		if pattern[i] == '\\' && i+1 < len(pattern) {
			esc := pattern[i : i+2]
			if esc == `\Z` || esc == `\z` {
				result.WriteString(`\z`)
				i += 2
				continue
			}
			if cur.ascii {
				if expanded, ok := expandASCIIOutsideClass(esc[1]); ok {
					result.WriteString(expanded)
					i += 2
					continue
				}
			}
			result.WriteString(esc)
			i += 2
			continue
		}

		if strings.HasPrefix(pattern[i:], "(?#") {
			if closeOffset := strings.IndexByte(pattern[i+3:], ')'); closeOffset >= 0 {
				end := i + 3 + closeOffset + 1
				result.WriteString(pattern[i:end])
				i = end
			} else {
				result.WriteString(pattern[i:])
				i = len(pattern)
			}
			continue
		}

		if strings.HasPrefix(pattern[i:], "(?P<") {
			stack = append(stack, *cur)
			result.WriteString("(?<")
			i += len("(?P<")
			continue
		}

		if strings.HasPrefix(pattern[i:], "(?P=") {
			nameStart := i + len("(?P=")
			if name, _, ok := strings.Cut(pattern[nameStart:], ")"); ok {
				result.WriteString(`\k<` + name + ">")
				i = nameStart + len(name) + 1
			} else {
				result.WriteString(pattern[i:])
				i = len(pattern)
			}
			continue
		}

		if strings.HasPrefix(pattern[i:], "(?") {
			if rewritten, nextIdx, frame, push, matched := parsePythonInlineFlags(pattern, i, *cur); matched {
				result.WriteString(rewritten)
				if push {
					stack = append(stack, frame)
				} else {
					*cur = frame
				}
				i = nextIdx
				continue
			}
		}

		if pattern[i] == '[' {
			inClass = true
			classAtStart = true
			result.WriteByte('[')
			i++
			continue
		}
		if pattern[i] == '(' {
			stack = append(stack, *cur)
			result.WriteByte('(')
			i++
			continue
		}
		if pattern[i] == ')' {
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			result.WriteByte(')')
			i++
			continue
		}
		if pattern[i] == '{' {
			if end, digits, ok := parseCommaLeadingBrace(pattern, i); ok {
				result.WriteString("{0," + digits + "}")
				i = end
				continue
			}
		}

		result.WriteByte(pattern[i])
		i++
	}
	return result.String()
}

func expandASCIIOutsideClass(code byte) (string, bool) {
	switch code {
	case 'd':
		return `[0-9]`, true
	case 'D':
		return `[^0-9]`, true
	case 'w':
		return `[a-zA-Z0-9_]`, true
	case 'W':
		return `[^a-zA-Z0-9_]`, true
	case 's':
		return `[ \t\n\r\f\v]`, true
	case 'S':
		return `[^ \t\n\r\f\v]`, true
	case 'b':
		return `(?:(?<=[a-zA-Z0-9_])(?![a-zA-Z0-9_])|(?<![a-zA-Z0-9_])(?=[a-zA-Z0-9_]))`, true
	case 'B':
		return `(?:(?<=[a-zA-Z0-9_])(?=[a-zA-Z0-9_])|(?<![a-zA-Z0-9_])(?![a-zA-Z0-9_]))`, true
	default:
		return "", false
	}
}

func expandASCIIInClass(code byte) (string, bool) {
	switch code {
	case 'd':
		return `0-9`, true
	case 'D':
		return `\x00-\x2f\x3a-\x{10ffff}`, true
	case 'w':
		return `a-zA-Z0-9_`, true
	case 'W':
		return `\x00-\x2f\x3a-\x40\x5b-\x5e\x60\x7b-\x{10ffff}`, true
	case 's':
		return ` \t\n\r\f\v`, true
	case 'S':
		return `\x00-\x08\x0e-\x1f\x21-\x{10ffff}`, true
	default:
		return "", false
	}
}

func parsePythonInlineFlags(pattern string, start int, cur pythonFlagFrame) (rewritten string, nextIdx int, out pythonFlagFrame, push bool, matched bool) {
	j := start + 2
	if j >= len(pattern) {
		return "", 0, cur, false, false
	}
	for j < len(pattern) && pattern[j] != ')' && pattern[j] != ':' {
		switch pattern[j] {
		case 'a', 'i', 'L', 'm', 's', 'u', 'x', '-':
			j++
		default:
			return "", 0, cur, false, false
		}
	}
	if j >= len(pattern) || j == start+2 {
		return "", 0, cur, false, false
	}
	delim := pattern[j]
	flags := pattern[start+2 : j]
	next := cur
	var posFlags strings.Builder
	var negFlags strings.Builder
	neg := false
	for k := 0; k < len(flags); k++ {
		ch := flags[k]
		if ch == '-' {
			if neg {
				return "", 0, cur, false, false
			}
			neg = true
			continue
		}
		if neg {
			switch ch {
			case 'i', 'm', 's':
				negFlags.WriteByte(ch)
			case 'x':
				next.verbose = false
				negFlags.WriteByte(ch)
			default:
				return "", 0, cur, false, false
			}
		} else {
			switch ch {
			case 'a':
				next.ascii = true
			case 'u':
				next.ascii = false
			case 'L':
				// locale 标志在 Go/UTF-8 字符串语义下无可移植双字节表，移除以放行规则编译
			case 'x':
				next.verbose = true
				posFlags.WriteByte(ch)
			case 'i', 'm', 's':
				posFlags.WriteByte(ch)
			}
		}
	}
	kept := posFlags.String()
	if negFlags.Len() > 0 {
		kept += "-" + negFlags.String()
	}
	if delim == ')' {
		if kept != "" {
			rewritten = "(?" + kept + ")"
		}
		return rewritten, j + 1, next, false, true
	}
	// delim == ':'
	if kept != "" {
		rewritten = "(?" + kept + ":"
	} else {
		rewritten = "(?:"
	}
	return rewritten, j + 1, next, true, true
}

func parseCommaLeadingBrace(pattern string, start int) (int, string, bool) {
	if start+2 >= len(pattern) || pattern[start+1] != ',' {
		return 0, "", false
	}
	j := start + 2
	for j < len(pattern) && pattern[j] >= '0' && pattern[j] <= '9' {
		j++
	}
	if j == start+2 || j >= len(pattern) || pattern[j] != '}' {
		return 0, "", false
	}
	return j + 1, pattern[start+2 : j], true
}

type quantifierGroupFrame struct {
	prefix      string
	parts       []string
	lastAtomIdx int
	verbose     bool
}

func rewritePossessiveQuantifiers(pattern string) string {
	stack := []*quantifierGroupFrame{{lastAtomIdx: -1}}

	appendNonAtom := func(f *quantifierGroupFrame, s string) {
		f.parts = append(f.parts, s)
		f.lastAtomIdx = -1
	}
	appendAtom := func(f *quantifierGroupFrame, s string) {
		f.parts = append(f.parts, s)
		f.lastAtomIdx = len(f.parts) - 1
	}

	for i := 0; i < len(pattern); {
		cur := stack[len(stack)-1]

		if cur.verbose && pattern[i] == '#' {
			end := strings.IndexByte(pattern[i:], '\n')
			if end < 0 {
				appendNonAtom(cur, pattern[i:])
				i = len(pattern)
			} else {
				appendNonAtom(cur, pattern[i:i+end+1])
				i += end + 1
			}
			continue
		}

		if cur.verbose && isASCIIWhitespace(pattern[i]) {
			// 在 (?x) 模式下，原子与量词之间的空白不打断原子归属，除非后面没有紧跟量词
			j := i + 1
			for j < len(pattern) && isASCIIWhitespace(pattern[j]) {
				j++
			}
			cur.parts = append(cur.parts, pattern[i:j])
			i = j
			continue
		}

		if pattern[i] == '\\' {
			atom, nextIdx, quantifiable := scanEscapeAtom(pattern, i)
			if quantifiable {
				appendAtom(cur, atom)
			} else {
				appendNonAtom(cur, atom)
			}
			i = nextIdx
			continue
		}

		if pattern[i] == '[' {
			end := scanCharClassEnd(pattern, i)
			appendAtom(cur, pattern[i:end])
			i = end
			continue
		}

		if strings.HasPrefix(pattern[i:], "(?#") {
			if closeOffset := strings.IndexByte(pattern[i+3:], ')'); closeOffset >= 0 {
				end := i + 3 + closeOffset + 1
				appendNonAtom(cur, pattern[i:end])
				i = end
			} else {
				appendNonAtom(cur, pattern[i:])
				i = len(pattern)
			}
			continue
		}

		if strings.HasPrefix(pattern[i:], "(?") {
			if prefix, nextIdx, nextVerbose, isSetter, ok := scanGroupPrefix(pattern, i, cur.verbose); ok {
				if isSetter {
					cur.verbose = nextVerbose
					appendNonAtom(cur, prefix)
				} else {
					stack = append(stack, &quantifierGroupFrame{
						prefix:      prefix,
						lastAtomIdx: -1,
						verbose:     nextVerbose,
					})
				}
				i = nextIdx
				continue
			}
		}

		if pattern[i] == '(' {
			stack = append(stack, &quantifierGroupFrame{
				prefix:      "(",
				lastAtomIdx: -1,
				verbose:     cur.verbose,
			})
			i++
			continue
		}

		if pattern[i] == ')' {
			if len(stack) > 1 {
				frame := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				parent := stack[len(stack)-1]
				groupText := frame.prefix + strings.Join(frame.parts, "") + ")"
				if isLookaroundPrefix(frame.prefix) {
					appendNonAtom(parent, groupText)
				} else {
					appendAtom(parent, groupText)
				}
			} else {
				appendNonAtom(cur, ")")
			}
			i++
			continue
		}

		if pattern[i] == '|' || pattern[i] == '^' || pattern[i] == '$' {
			appendNonAtom(cur, pattern[i:i+1])
			i++
			continue
		}

		if cur.lastAtomIdx >= 0 {
			if quant, nextIdx, ok := scanQuantifier(pattern, i); ok {
				if nextIdx < len(pattern) && pattern[nextIdx] == '+' {
					cur.parts[cur.lastAtomIdx] = "(?>" + cur.parts[cur.lastAtomIdx] + quant + ")"
					i = nextIdx + 1
				} else if nextIdx < len(pattern) && pattern[nextIdx] == '?' {
					cur.parts[cur.lastAtomIdx] += quant + "?"
					i = nextIdx + 1
				} else {
					cur.parts[cur.lastAtomIdx] += quant
					i = nextIdx
				}
				cur.lastAtomIdx = -1
				continue
			}
		}

		_, size := utf8.DecodeRuneInString(pattern[i:])
		if size <= 0 {
			size = 1
		}
		appendAtom(cur, pattern[i:i+size])
		i += size
	}

	for len(stack) > 1 {
		frame := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		parent := stack[len(stack)-1]
		parent.parts = append(parent.parts, frame.prefix+strings.Join(frame.parts, ""))
	}
	return strings.Join(stack[0].parts, "")
}

func isASCIIWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return true
	default:
		return false
	}
}

func scanEscapeAtom(pattern string, start int) (string, int, bool) {
	if start+1 >= len(pattern) {
		return `\`, start + 1, false
	}
	code := pattern[start+1]
	switch code {
	case 'b', 'B', 'A', 'Z', 'z', 'G':
		return pattern[start : start+2], start + 2, false
	case 'k':
		if start+2 < len(pattern) && (pattern[start+2] == '<' || pattern[start+2] == '\'') {
			closeCh := byte('>')
			if pattern[start+2] == '\'' {
				closeCh = '\''
			}
			if end := strings.IndexByte(pattern[start+3:], closeCh); end >= 0 {
				return pattern[start : start+3+end+1], start + 3 + end + 1, true
			}
		}
	case 'p', 'P', 'x', 'u':
		if start+2 < len(pattern) && pattern[start+2] == '{' {
			if end := strings.IndexByte(pattern[start+3:], '}'); end >= 0 {
				return pattern[start : start+3+end+1], start + 3 + end + 1, true
			}
		}
		if code == 'x' && start+4 <= len(pattern) {
			return pattern[start : start+4], start + 4, true
		}
		if code == 'u' && start+6 <= len(pattern) {
			return pattern[start : start+6], start + 6, true
		}
	case 'U':
		if start+10 <= len(pattern) {
			return pattern[start : start+10], start + 10, true
		}
	case 'c':
		if start+3 <= len(pattern) {
			return pattern[start : start+3], start + 3, true
		}
	}
	_, size := utf8.DecodeRuneInString(pattern[start+1:])
	if size <= 0 {
		size = 1
	}
	return pattern[start : start+1+size], start + 1 + size, true
}

func scanCharClassEnd(pattern string, start int) int {
	i := start + 1
	atStart := true
	for i < len(pattern) {
		if pattern[i] == '\\' && i+1 < len(pattern) {
			i += 2
			atStart = false
			continue
		}
		if pattern[i] == '^' && atStart {
			i++
			continue
		}
		if pattern[i] == ']' && !atStart {
			return i + 1
		}
		i++
		atStart = false
	}
	return len(pattern)
}

func scanGroupPrefix(pattern string, start int, curVerbose bool) (prefix string, nextIdx int, nextVerbose bool, isSetter bool, ok bool) {
	if start+2 >= len(pattern) {
		return "", 0, curVerbose, false, false
	}
	for _, p := range []string{"(?<=", "(?<!", "(?=", "(?!", "(?>", "(?:"} {
		if strings.HasPrefix(pattern[start:], p) {
			return p, start + len(p), curVerbose, false, true
		}
	}
	if strings.HasPrefix(pattern[start:], "(?<") {
		if closeOffset := strings.IndexByte(pattern[start+3:], '>'); closeOffset >= 0 {
			end := start + 3 + closeOffset + 1
			return pattern[start:end], end, curVerbose, false, true
		}
	}
	if strings.HasPrefix(pattern[start:], "(?(") {
		return "(?(", start + 3, curVerbose, false, true
	}
	j := start + 2
	for j < len(pattern) && pattern[j] != ')' && pattern[j] != ':' {
		switch pattern[j] {
		case 'i', 'm', 's', 'n', 'x', 'r', 'd', 'e', 'u', '-':
			j++
		default:
			return "", 0, curVerbose, false, false
		}
	}
	if j >= len(pattern) || j == start+2 {
		return "", 0, curVerbose, false, false
	}
	nextVerbose = curVerbose
	neg := false
	for k := start + 2; k < j; k++ {
		if pattern[k] == '-' {
			neg = true
			continue
		}
		if pattern[k] == 'x' {
			nextVerbose = !neg
		}
	}
	if pattern[j] == ')' {
		return pattern[start : j+1], j + 1, nextVerbose, true, true
	}
	return pattern[start : j+1], j + 1, nextVerbose, false, true
}

func isLookaroundPrefix(prefix string) bool {
	return prefix == "(?=" || prefix == "(?!" || prefix == "(?<=" || prefix == "(?<!"
}

func scanQuantifier(pattern string, start int) (string, int, bool) {
	switch pattern[start] {
	case '*', '+', '?':
		return pattern[start : start+1], start + 1, true
	case '{':
		j := start + 1
		mStart := j
		for j < len(pattern) && pattern[j] >= '0' && pattern[j] <= '9' {
			j++
		}
		if j == mStart {
			return "", 0, false
		}
		if j < len(pattern) && pattern[j] == ',' {
			j++
			for j < len(pattern) && pattern[j] >= '0' && pattern[j] <= '9' {
				j++
			}
		}
		if j >= len(pattern) || pattern[j] != '}' {
			return "", 0, false
		}
		if _, err := strconv.Atoi(pattern[mStart:j]); err != nil {
			// 仅在单数字时校验溢出；带逗号时由 regexp2 校验
			if !strings.ContainsRune(pattern[mStart:j], ',') {
				return "", 0, false
			}
		}
		return pattern[start : j+1], j + 1, true
	default:
		return "", 0, false
	}
}

func (f *MessageFilters) dropSender(userID string, isSelf bool) bool {
	_, banned := f.banUsers[userID]
	return banned || (f.ignoreSelfMessage && isSelf)
}

func (f *MessageFilters) dropText(plainText string) (bool, string) {
	if !f.regexEnabled {
		return false, ""
	}
	matched := false
	for _, pattern := range f.regexPatterns {
		match, err := pattern.MatchString(plainText)
		if err != nil {
			zap.L().Warn("OneBot 正则匹配超时", zap.String("pattern", pattern.String()))
		}
		if match {
			matched = true
			break
		}
	}
	if f.regexMode == "whitelist" {
		if !matched {
			return true, "regex_whitelist"
		}
		return false, ""
	}
	if matched {
		return true, "regex_blacklist"
	}
	return false, ""
}
