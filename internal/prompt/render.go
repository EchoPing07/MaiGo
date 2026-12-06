package prompt

import (
	"fmt"
	"strings"
	"sync"
	"unicode"
)

// 与 MaiBot PromptManager 相同的转义字符，便于在模板中写 JSON 示例
const (
	leftBraceEscape  = "\uFDE9"
	rightBraceEscape = "\uFDEA"
)

const (
	maxRenderDepth            = 10
	maxCompiledTemplates      = 512
	maxCacheableTemplateBytes = 128 << 10
)

type templateSegment struct {
	literal  string
	fieldIdx int
}

type compiledTemplate struct {
	segments        []templateSegment
	fields          []string
	hasUnnamedBrace bool
	literalLen      int
}

var (
	compiledTemplateMu    sync.RWMutex
	compiledTemplateCache = make(map[string]*compiledTemplate, 128)
)

// escapeLiteralBraces 将 {{ / }} 转为占位符，避免与字段占位符冲突
func escapeLiteralBraces(template string) string {
	template = strings.ReplaceAll(template, "{{", leftBraceEscape)
	return strings.ReplaceAll(template, "}}", rightBraceEscape)
}

func restoreLiteralBraces(rendered string) string {
	rendered = strings.ReplaceAll(rendered, leftBraceEscape, "{")
	return strings.ReplaceAll(rendered, rightBraceEscape, "}")
}

func getCompiledTemplate(template string) *compiledTemplate {
	if len(template) > maxCacheableTemplateBytes {
		return compileTemplate(template)
	}
	compiledTemplateMu.RLock()
	cached, ok := compiledTemplateCache[template]
	compiledTemplateMu.RUnlock()
	if ok {
		return cached
	}
	compiled := compileTemplate(template)
	compiledTemplateMu.Lock()
	if len(compiledTemplateCache) >= maxCompiledTemplates {
		compiledTemplateCache = make(map[string]*compiledTemplate, 128)
	}
	compiledTemplateCache[template] = compiled
	compiledTemplateMu.Unlock()
	return compiled
}

func compileTemplate(template string) *compiledTemplate {
	escaped := escapeLiteralBraces(template)
	hasUnnamedBrace := strings.Contains(escaped, "{}")

	var segments []templateSegment
	var fields []string
	fieldIndex := make(map[string]int)
	literalStart := 0
	literalLen := 0

	flushLiteral := func(end int) {
		if end <= literalStart {
			return
		}
		lit := restoreLiteralBraces(escaped[literalStart:end])
		literalLen += len(lit)
		segments = append(segments, templateSegment{literal: lit, fieldIdx: -1})
	}

	for i := 0; i < len(escaped); i++ {
		if escaped[i] != '{' {
			continue
		}
		j := i + 1
		if j >= len(escaped) || !isFieldStart(rune(escaped[j])) {
			continue
		}
		start := j
		for j < len(escaped) && isFieldPart(rune(escaped[j])) {
			j++
		}
		if j >= len(escaped) || escaped[j] != '}' {
			continue
		}
		flushLiteral(i)
		name := escaped[start:j]
		idx, ok := fieldIndex[name]
		if !ok {
			idx = len(fields)
			fieldIndex[name] = idx
			fields = append(fields, name)
		}
		segments = append(segments, templateSegment{fieldIdx: idx})
		i = j
		literalStart = j + 1
	}
	flushLiteral(len(escaped))

	return &compiledTemplate{
		segments:        segments,
		fields:          fields,
		hasUnnamedBrace: hasUnnamedBrace,
		literalLen:      literalLen,
	}
}

// extractFieldNames 解析模板中的命名字段，忽略已转义的大括号
func extractFieldNames(template string) []string {
	return getCompiledTemplate(template).fields
}

func isFieldStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func isFieldPart(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

type fieldResolver func(name string) (string, bool, error)

func renderTemplate(template string, resolve fieldResolver, depth int) (string, error) {
	if depth > maxRenderDepth {
		return "", fmt.Errorf("prompt 渲染递归过深（>%d 层）", maxRenderDepth)
	}
	compiled := getCompiledTemplate(template)
	if compiled.hasUnnamedBrace {
		return "", fmt.Errorf("模板中不允许未命名占位符 {}")
	}
	if len(compiled.fields) == 0 {
		if len(compiled.segments) == 0 {
			return "", nil
		}
		return compiled.segments[0].literal, nil
	}

	var stackValues [16]string
	var values []string
	if len(compiled.fields) <= len(stackValues) {
		values = stackValues[:len(compiled.fields)]
	} else {
		values = make([]string, len(compiled.fields))
	}
	for i, name := range compiled.fields {
		value, ok, err := resolve(name)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("缺少占位符 %q 的值", name)
		}
		values[i] = value
	}

	totalLen := compiled.literalLen
	for _, seg := range compiled.segments {
		if seg.fieldIdx >= 0 {
			totalLen += len(values[seg.fieldIdx])
		}
	}

	var b strings.Builder
	b.Grow(totalLen)
	for _, seg := range compiled.segments {
		if seg.fieldIdx < 0 {
			b.WriteString(seg.literal)
		} else {
			b.WriteString(values[seg.fieldIdx])
		}
	}
	return b.String(), nil
}
