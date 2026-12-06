package bootstrap

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	imagememory "MaiGo/internal/A_memorix/core/image"
	"MaiGo/internal/chat/image_system"
	"MaiGo/internal/common/utils"
	"MaiGo/internal/config"
	maibotcfg "MaiGo/internal/config/maibot"
	"MaiGo/internal/emoji_system"
	"MaiGo/internal/platform_io/drivers/onebot"
	memorywriteback "MaiGo/internal/services/memory_writeback"
)

const (
	maxInboundImageDownloadBytes int64 = 64 * 1024 * 1024
	maxConcurrentInboundImages         = 4
)

// chatImagePreprocessor 在 Agent 消费消息前缓存图片并处理过大图片，描述在后台生成。
type chatImagePreprocessor struct {
	manager  *imagesystem.Manager
	settings func() imagesystem.ImageSettings

	holderMu sync.RWMutex
	holder   *maibotcfg.InstanceHolder

	diskCacheMu     sync.Mutex
	diskCacheLoaded bool
	diskCacheExists bool
	diskCacheSize   int64
	diskCacheMod    int64
	diskCacheVal    imagesystem.ImageSettings
}

func newChatImagePreprocessor(manager *imagesystem.Manager, holders ...*maibotcfg.InstanceHolder) *chatImagePreprocessor {
	var holder *maibotcfg.InstanceHolder
	for _, candidate := range holders {
		if candidate != nil {
			holder = candidate
			break
		}
	}
	p := &chatImagePreprocessor{
		manager: manager,
		holder:  holder,
	}
	p.settings = p.loadSettings
	return p
}

func (p *chatImagePreprocessor) SetInstanceHolder(holder *maibotcfg.InstanceHolder) {
	if p == nil {
		return
	}
	p.holderMu.Lock()
	p.holder = holder
	p.holderMu.Unlock()
}

func (p *chatImagePreprocessor) loadSettings() imagesystem.ImageSettings {
	if p == nil || p.manager == nil {
		return imagesystem.DefaultImageSettings("")
	}
	root := p.manager.Root()
	p.holderMu.RLock()
	holder := p.holder
	p.holderMu.RUnlock()
	if holder != nil {
		if cfg := holder.Config(); cfg != nil {
			return imageSettingsFromInstanceConfig(root, cfg)
		}
	}
	return p.loadDiskSettingsCached(root)
}

func imageSettingsFromInstanceConfig(root string, cfg *maibotcfg.InstanceConfig) imagesystem.ImageSettings {
	settings := imagesystem.DefaultImageSettings(root)
	if cfg == nil {
		return imagesystem.NormalizeImageSettings(settings)
	}
	visual := cfg.Bot.Visual
	settings.HandleOversizedImages = visual.HandleOversizedImages
	settings.MaxImageSizeMB = visual.MaxImageSizeMb
	settings.OversizedImageHandleMethod = visual.OversizedImageHandleMethod
	settings.CacheCleanup = imagesystem.ImageCacheCleanupSettings{
		Enabled:                   visual.ImageCacheCleanup.Enabled,
		CheckIntervalHours:        visual.ImageCacheCleanup.CheckIntervalHours,
		ImageFileRetentionDays:    visual.ImageCacheCleanup.ImageFileRetentionDays,
		NoFileResultRetentionDays: visual.ImageCacheCleanup.NoFileResultRetentionDays,
	}
	return imagesystem.NormalizeImageSettings(settings)
}

func (p *chatImagePreprocessor) loadDiskSettingsCached(root string) imagesystem.ImageSettings {
	defaults := imagesystem.DefaultImageSettings(root)
	configPath := filepath.Join(defaults.Root, "config", "bot_config.toml")
	info, err := os.Stat(configPath)
	exists := err == nil && info.Mode().IsRegular()
	var size, modTime int64
	if exists {
		size = info.Size()
		modTime = info.ModTime().UnixNano()
	}

	p.diskCacheMu.Lock()
	if p.diskCacheLoaded && p.diskCacheExists == exists && p.diskCacheSize == size && p.diskCacheMod == modTime {
		cached := p.diskCacheVal
		p.diskCacheMu.Unlock()
		return cached
	}
	p.diskCacheMu.Unlock()

	loaded := imagesystem.LoadImageSettingsFromRoot(root)
	p.diskCacheMu.Lock()
	p.diskCacheLoaded = true
	p.diskCacheExists = exists
	p.diskCacheSize = size
	p.diskCacheMod = modTime
	p.diskCacheVal = loaded
	p.diskCacheMu.Unlock()
	return loaded
}

// Process 预处理消息中的图片，失败时保留原图交给 Agent 的既有媒体链路
func (p *chatImagePreprocessor) Process(ctx context.Context, msg *onebot.ConversationMessage, sessionID string) {
	if p == nil || p.manager == nil || msg == nil || len(msg.Images) == 0 {
		return
	}
	settings := p.settings()
	type imageResult struct {
		image onebot.ImageInfo
		keep  bool
	}
	results := make([]imageResult, len(msg.Images))
	if len(msg.Images) == 1 {
		img := msg.Images[0]
		ref := imageRefForPreprocess(img)
		if !preprocessableImageRef(ref) {
			results[0] = imageResult{image: img, keep: true}
		} else {
			updated, keep, err := p.processOne(ctx, ref, img, settings, sessionID)
			if err != nil {
				zap.L().Warn("图片预处理失败，保留原图交给 Agent",
					zap.Int("image_index", 0), zap.String("url", ref), zap.Error(err))
				results[0] = imageResult{image: img, keep: true}
			} else {
				results[0] = imageResult{image: updated, keep: keep}
			}
		}
	} else {
		sem := make(chan struct{}, maxConcurrentInboundImages)
		var wg sync.WaitGroup
		for index, image := range msg.Images {
			ref := imageRefForPreprocess(image)
			if !preprocessableImageRef(ref) {
				results[index] = imageResult{image: image, keep: true}
				continue
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, img onebot.ImageInfo, imgRef string) {
				defer wg.Done()
				defer func() { <-sem }()
				updated, keep, err := p.processOne(ctx, imgRef, img, settings, sessionID)
				if err != nil {
					zap.L().Warn("图片预处理失败，保留原图交给 Agent",
						zap.Int("image_index", idx), zap.String("url", imgRef), zap.Error(err))
					results[idx] = imageResult{image: img, keep: true}
					return
				}
				results[idx] = imageResult{image: updated, keep: keep}
			}(index, image, ref)
		}
		wg.Wait()
	}

	kept := make([]onebot.ImageInfo, 0, len(msg.Images))
	remap := make([]int, len(msg.Images))
	for index, res := range results {
		if !res.keep {
			remap[index] = -1
			continue
		}
		kept = append(kept, res.image)
		remap[index] = len(kept) - 1
	}
	msg.Images = kept
	if len(msg.MessageParts) == 0 {
		return
	}
	parts := make([]onebot.MessagePart, 0, len(msg.MessageParts))
	for _, part := range msg.MessageParts {
		if part.Kind == "image" {
			if part.Index < 0 || part.Index >= len(remap) || remap[part.Index] < 0 {
				continue
			}
			part.Index = remap[part.Index]
		}
		parts = append(parts, part)
	}
	msg.MessageParts = parts
}

func imageRefForPreprocess(image onebot.ImageInfo) string {
	ref := strings.TrimSpace(image.URL)
	if ref == "" {
		ref = strings.TrimSpace(image.File)
	}
	return ref
}

func (p *chatImagePreprocessor) processOne(ctx context.Context, ref string, image onebot.ImageInfo, settings imagesystem.ImageSettings, sessionID string) (onebot.ImageInfo, bool, error) {
	data, err := fetchInboundImageBytes(ctx, ref, maxInboundImageDownloadBytes)
	if err != nil {
		return image, true, err
	}
	kind := imagesystem.ReceiveKindImage
	if image.SubType == 1 {
		kind = imagesystem.ReceiveKindEmoji
	}
	sum := sha256.Sum256(data)
	components := []imagesystem.ReceiveComponent{{
		Kind: kind,
		Image: &imagesystem.ReceiveImage{
			Data:  data,
			Hash:  hex.EncodeToString(sum[:]),
			Emoji: image.SubType == 1,
		},
	}}
	retained, report, err := imagesystem.ProcessReceivedImages(components, imagesystem.OversizedImageOptions{
		HandleOversizedImages: settings.HandleOversizedImages,
		MaxImageSizeBytes:     settings.MaxImageSizeBytes(),
		HandleMethod:          imagesystem.OversizedImageHandleMethod(settings.OversizedImageHandleMethod),
	})
	if err != nil {
		return image, true, err
	}
	if len(retained) == 0 {
		zap.L().Info("入站图片按配置丢弃",
			zap.String("url", ref), zap.Int64("discarded_bytes", report.DiscardedBytes))
		return image, false, nil
	}
	if report.CompressedCount > 0 && retained[0].Image != nil {
		data = retained[0].Image.Data
		image.File = ""
	}
	// 复用已取得的图片内容，避免 Agent 再向适配器下载同一张图。
	if report.CompressedCount > 0 || image.URL == "" || !strings.HasPrefix(strings.ToLower(ref), "data:image/") {
		image.URL = "data:" + onebot.SniffImageMime(data) + ";base64," + base64.StdEncoding.EncodeToString(data)
	}
	// 表情包走表情系统缓存与描述，才能入库并参与收藏与维护；描述异步构建不阻塞入站
	if image.SubType == 1 {
		description, _, emojiErr := emojisystem.DefaultRegistry().GetEmojiDescriptionForSession(ctx, data, "", false, sessionID)
		if emojiErr != nil {
			zap.L().Warn("表情包缓存失败", zap.String("url", ref), zap.Error(emojiErr))
		} else if text := strings.TrimSpace(description.Description); text != "" {
			image.Desc = text
		}
		return image, true, nil
	}
	image.RecognitionHash = retained[0].Image.Hash
	description, descErr := p.manager.GetImageDescription(ctx, image.RecognitionHash, data, false)
	if descErr != nil {
		zap.L().Warn("图片缓存或描述调度失败，保留空描述", zap.String("url", ref), zap.Error(descErr))
	} else if strings.TrimSpace(description) != "" {
		image.Desc = description
	}
	return image, true, nil
}

func fetchInboundImageBytes(ctx context.Context, ref string, maxBytes int64) ([]byte, error) {
	if strings.HasPrefix(strings.ToLower(ref), "data:") {
		return decodeInboundDataURLImage(ref, maxBytes)
	}
	downloadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := utils.OpenPublicHTTP(downloadCtx, ref)
	if err != nil {
		return nil, fmt.Errorf("下载图片失败: %w", err)
	}
	defer resp.Body.Close()
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("图片大小超过限制: %d > %d", resp.ContentLength, maxBytes)
	}
	var reader io.Reader = resp.Body
	if maxBytes > 0 {
		reader = io.LimitReader(resp.Body, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("读取图片内容失败: %w", err)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("图片大小超过限制")
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("图片内容为空")
	}
	return data, nil
}

func decodeInboundDataURLImage(rawURL string, maxBytes int64) ([]byte, error) {
	comma := strings.Index(rawURL, ",")
	if comma < 0 {
		return nil, fmt.Errorf("图片 data URL 缺少数据部分")
	}
	header := strings.ToLower(rawURL[len("data:"):comma])
	if !strings.HasPrefix(header, "image/") || !strings.Contains(header, ";base64") {
		return nil, fmt.Errorf("不支持的图片 data URL")
	}
	payload := rawURL[comma+1:]
	if maxBytes > 0 && int64(base64.StdEncoding.DecodedLen(len(payload))) > maxBytes {
		return nil, fmt.Errorf("图片大小超过限制")
	}
	content, err := base64.StdEncoding.Strict().DecodeString(payload)
	if err != nil {
		return nil, fmt.Errorf("图片 base64 解码失败: %w", err)
	}
	if len(content) == 0 {
		return nil, fmt.Errorf("图片内容为空")
	}
	if maxBytes > 0 && int64(len(content)) > maxBytes {
		return nil, fmt.Errorf("图片大小超过限制")
	}
	return content, nil
}

func preprocessableImageRef(ref string) bool {
	lower := strings.ToLower(strings.TrimSpace(ref))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:image/")
}

// imageMemorySyncBridge 在后台 VLM 描述完成后把描述同步到 A_Memorix 图片记忆
type imageMemorySyncBridge struct {
	enabled      func() bool
	store        imagesystem.Store
	instanceRoot string
}

// SyncImageDescription 实现 imagesystem.MemorySync，并兼容原图 SHA-256 与媒体缓存 WebP SHA-256
func (b *imageMemorySyncBridge) SyncImageDescription(ctx context.Context, imageHash, text string) error {
	if b == nil || (b.enabled != nil && !b.enabled()) {
		return nil
	}
	hash := strings.TrimSpace(imageHash)
	description := strings.TrimSpace(text)
	if hash == "" || description == "" {
		return nil
	}
	runtime := memorywriteback.CurrentImageMemoryRuntime()
	if runtime == nil {
		return nil
	}
	targetHash := b.resolveTargetAssetHash(ctx, runtime, hash)
	_, err := memorywriteback.CurrentImageMemoryAction(ctx, "describe", map[string]any{
		"content_hash": targetHash,
		"text":         description,
	})
	return err
}

func (b *imageMemorySyncBridge) resolveTargetAssetHash(ctx context.Context, runtime *imagememory.ImageMemoryRuntime, origHash string) string {
	meta := runtime.MetadataStore()
	if meta == nil {
		return origHash
	}
	origAsset, _ := meta.GetImageAssetByHash(origHash)
	if b.store == nil {
		return origHash
	}
	record, err := b.store.GetByHash(ctx, origHash, imagesystem.ImageTypeImage)
	if err != nil || record == nil || strings.TrimSpace(record.FullPath) == "" {
		return origHash
	}
	fullPath, err := imagesystem.ResolveStoredImagePath(b.instanceRoot, record.FullPath)
	if err != nil {
		return origHash
	}
	origBytes, err := os.ReadFile(fullPath)
	if err != nil || len(origBytes) == 0 {
		return origHash
	}
	md5Sum := md5.Sum(origBytes)
	webpPath := filepath.Join(config.Boot().MediaDir, "image", hex.EncodeToString(md5Sum[:])+".webp")
	webpBytes, err := os.ReadFile(webpPath)
	if err != nil || len(webpBytes) == 0 {
		return origHash
	}
	shaSum := sha256.Sum256(webpBytes)
	webpHash := hex.EncodeToString(shaSum[:])
	if webpHash == "" || webpHash == origHash {
		return origHash
	}
	if webpAsset, _ := meta.GetImageAssetByHash(webpHash); webpAsset != nil {
		return webpHash
	}
	if origAsset != nil {
		return origHash
	}
	return webpHash
}
