package snowluma

import (
	"strings"
	"time"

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

func pythonPattern(pattern string) string {
	var result strings.Builder
	inClass := false
	for i := 0; i < len(pattern); {
		switch {
		case pattern[i] == '\\' && i+1 < len(pattern):
			escape := pattern[i : i+2]
			if !inClass && (escape == `\Z` || escape == `\z`) {
				escape = `\z`
			}
			result.WriteString(escape)
			i += 2
		case !inClass && strings.HasPrefix(pattern[i:], "(?P<"):
			result.WriteString("(?<")
			i += len("(?P<")
		case !inClass && strings.HasPrefix(pattern[i:], "(?P="):
			nameStart := i + len("(?P=")
			if name, _, ok := strings.Cut(pattern[nameStart:], ")"); ok {
				result.WriteString(`\k<` + name + ">")
				i = nameStart + len(name) + 1
			} else {
				result.WriteString(pattern[i:])
				i = len(pattern)
			}
		default:
			if pattern[i] == '[' {
				inClass = true
			} else if pattern[i] == ']' {
				inClass = false
			}
			result.WriteByte(pattern[i])
			i++
		}
	}
	return result.String()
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
