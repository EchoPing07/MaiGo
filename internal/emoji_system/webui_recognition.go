package emojisystem

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

var ErrEmojiRecognitionModel = errors.New("选定的视觉模型已不可用，请重新选择")

func (s *WebUIService) RecognitionModels() []string {
	s.registry.mu.RLock()
	router := s.registry.router
	s.registry.mu.RUnlock()
	out := []string{}
	if router == nil || router.ModelConfigFile() == nil {
		return out
	}
	config := router.ModelConfigFile()
	configured := config.ModelTaskConfig.Vlm.ModelList
	eligible := make(map[string]bool, len(config.Models))
	for _, model := range config.Models {
		if (model.ModelType == "" || model.ModelType == "llm") && (model.Visual || slices.Contains(configured, model.Name)) {
			eligible[model.Name] = true
		}
	}
	add := func(name string) {
		if eligible[name] {
			out = append(out, name)
			delete(eligible, name)
		}
	}
	for _, name := range configured {
		add(name)
	}
	for _, model := range config.Models {
		add(model.Name)
	}
	return out
}

func (s *WebUIService) Recognize(ctx context.Context, content []byte, modelName string) (EmojiTags, error) {
	if modelName != "" && !slices.Contains(s.RecognitionModels(), modelName) {
		return EmojiTags{}, ErrEmojiRecognitionModel
	}
	format, err := detectImageFormat(content)
	if err != nil {
		return EmojiTags{}, fmt.Errorf("%w: %v", ErrEmojiInvalidImage, err)
	}
	image, mime, kind, err := prepareVLMPayload(content, "emoji."+format)
	if err != nil {
		return EmojiTags{}, fmt.Errorf("%w: %v", ErrEmojiInvalidImage, err)
	}
	s.registry.mu.RLock()
	router, prompts := s.registry.router, s.registry.prompts
	s.registry.mu.RUnlock()
	raw, err := generateEmojiVLMWithModel(ctx, router, prompts, "emoji_grouped_tags", map[string]string{"image_type": kind}, image, mime, modelName)
	if err != nil {
		return EmojiTags{}, err
	}
	return validateEmojiTags(raw)
}

func (t EmojiTags) ValidateUpload() (EmojiTags, error) {
	t.EmotionTags = normalizeEmojiTags(t.EmotionTags)
	t.ContentTags = normalizeEmojiTags(t.ContentTags)
	if len(t.EmotionTags)+len(t.ContentTags) == 0 {
		return t, errors.New("请填写情绪或内容标签")
	}
	for _, tags := range [][]string{t.EmotionTags, t.ContentTags} {
		if len(tags) > 5 {
			return t, errors.New("每组标签最多 5 个")
		}
		for _, tag := range tags {
			if utf8.RuneCountInString(strings.TrimSpace(tag)) > 20 {
				return t, errors.New("每个标签最多 20 个字")
			}
		}
	}
	return t, nil
}
