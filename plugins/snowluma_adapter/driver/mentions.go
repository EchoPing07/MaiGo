package snowluma

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var faceIDs, facePattern = func() (map[string]string, *regexp.Regexp) {
	names := make(map[string]string, len(faceNames)+len(unicodeFaceNames))
	for id, name := range faceNames {
		current := names[name]
		if current == "" || len(id) < len(current) || (len(id) == len(current) && id < current) {
			names[name] = id
		}
	}
	for character, name := range unicodeFaceNames {
		if names[name] == "" {
			point, _ := utf8.DecodeRuneInString(character)
			names[name] = strconv.Itoa(int(point))
		}
	}
	pattern := alternation(names)
	return names, regexp.MustCompile(`\[(` + pattern + `)\]|/(` + pattern + `)`)
}()

func alternation(aliases map[string]string) string {
	names := make([]string, 0, len(aliases))
	for name := range aliases {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	for i, name := range names {
		names[i] = regexp.QuoteMeta(name)
	}
	return strings.Join(names, "|")
}

func convertTextFaces(segments []map[string]any) []map[string]any {
	return convertTextSegments(segments, facePattern, func(text string, match []int, _ int) map[string]any {
		nameStart, nameEnd := match[2], match[3]
		if nameStart < 0 {
			if (match[0] > 0 && strings.ContainsRune("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_/:", rune(text[match[0]-1]))) ||
				wordFollows(text, match[1]) {
				return nil
			}
			nameStart, nameEnd = match[4], match[5]
		}
		return map[string]any{"type": "face", "data": map[string]any{"id": faceIDs[text[nameStart:nameEnd]]}}
	})
}

func convertTextMentions(segments, members []map[string]any) []map[string]any {
	aliases := make(map[string]string)
	for _, member := range members {
		id := asString(member["user_id"])
		if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
			continue
		}
		for _, name := range []string{id, asString(member["card"]), asString(member["nickname"])} {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if previous, exists := aliases[name]; exists && previous != id {
				aliases[name] = ""
			} else {
				aliases[name] = id
			}
		}
	}
	for name, id := range aliases {
		if id == "" {
			delete(aliases, name)
		}
	}
	if len(aliases) == 0 {
		return segments
	}
	pattern := regexp.MustCompile(`@(` + alternation(aliases) + `)`)
	return convertTextSegments(segments, pattern, func(text string, match []int, cursor int) map[string]any {
		if wordFollows(text, match[1]) {
			return nil
		}
		if start := match[0]; start > 0 && start != cursor {
			before, _ := utf8.DecodeLastRuneInString(text[:start])
			if unicode.IsLetter(before) || unicode.IsNumber(before) || strings.ContainsRune("_@./\\", before) {
				return nil
			}
		}
		return map[string]any{"type": "at", "data": map[string]any{"qq": aliases[text[match[2]:match[3]]]}}
	})
}

func convertTextSegments(segments []map[string]any, pattern *regexp.Regexp, replacement func(string, []int, int) map[string]any) []map[string]any {
	result := make([]map[string]any, 0, len(segments))
	for _, segment := range segments {
		if segment["type"] != "text" {
			result = append(result, segment)
			continue
		}
		text := rawString(asMap(segment["data"])["text"])
		cursor := 0
		for _, match := range pattern.FindAllStringSubmatchIndex(text, -1) {
			part := replacement(text, match, cursor)
			if part == nil {
				continue
			}
			if cursor < match[0] {
				result = append(result, outboundText(text[cursor:match[0]]))
			}
			result = append(result, part)
			cursor = match[1]
		}
		if cursor == 0 || cursor < len(text) {
			result = append(result, outboundText(text[cursor:]))
		}
	}
	return result
}

func wordFollows(text string, end int) bool {
	next, _ := utf8.DecodeRuneInString(text[end:])
	return unicode.IsLetter(next) || unicode.IsNumber(next) || next == '_'
}
