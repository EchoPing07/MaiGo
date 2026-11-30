package snowluma

import (
	"regexp"
	"strings"
)

// MessageFilters 过滤发送者与处理后的消息正文。
type MessageFilters struct {
	banUsers          map[string]struct{}
	regexEnabled      bool
	regexMode         string
	regexPatterns     []*regexp.Regexp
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
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			continue
		}
		f.regexPatterns = append(f.regexPatterns, compiled)
	}
	return f
}

func (f *MessageFilters) dropSender(userID string, isSelf bool) bool {
	_, banned := f.banUsers[userID]
	return banned || (f.ignoreSelfMessage && isSelf)
}

func (f *MessageFilters) dropText(plainText string) (bool, string) {
	if !f.regexEnabled || len(f.regexPatterns) == 0 {
		return false, ""
	}
	matched := false
	for _, pattern := range f.regexPatterns {
		if pattern.MatchString(plainText) {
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
