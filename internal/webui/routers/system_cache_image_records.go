package webuiapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"MaiGo/internal/chat/image_system"
	emojisystem "MaiGo/internal/emoji_system"

	"gorm.io/gorm"
)

type imageRecordDeleteResult struct {
	removedRecords int
	thumbnailFiles int
	thumbnailBytes int64
}

func cacheImageRecordType(target string) (string, bool) {
	switch target {
	case "images":
		return imagesystem.ImageTypeImage, true
	case "emoji":
		return imagesystem.ImageTypeEmoji, true
	default:
		return "", false
	}
}

func withRemovedRecords(payload map[string]any, removedRecords int) map[string]any {
	payload["removed_records"] = removedRecords
	return payload
}

func (d Deps) deleteImageRecordsByType(ctx context.Context, imageType string) (int, error) {
	if d.Memory == nil {
		return 0, nil
	}
	db := d.Memory.GetDB().WithContext(ctx)
	result := db.Where("image_type = ?", imageType).Delete(&imagesystem.ImageRecord{})
	if result.Error != nil {
		return 0, result.Error
	}
	if imageType == imagesystem.ImageTypeEmoji && result.RowsAffected > 0 {
		if reg := emojisystem.DefaultRegistry(); reg != nil {
			_ = reg.Reload(ctx)
		}
	}
	return int(result.RowsAffected), nil
}

func (d Deps) deleteImageRecordsForFile(ctx context.Context, root, imageType, filePath string) (imageRecordDeleteResult, error) {
	out := imageRecordDeleteResult{}
	if d.Memory == nil {
		return out, nil
	}
	paths := []string{filePath}
	if stored, err := imagesystem.SerializeStoredImagePath(root, filePath); err == nil {
		paths = append(paths, stored)
	}
	db := d.Memory.GetDB().WithContext(ctx)
	var rows []imagesystem.ImageRecord
	if err := db.Where("image_type = ? AND full_path IN ?", imageType, paths).Find(&rows).Error; err != nil {
		return out, err
	}
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]uint, 0, len(rows))
	hashes := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		if hash := strings.TrimSpace(row.ImageHash); hash != "" {
			hashes = append(hashes, hash)
		}
	}
	result := db.Where("id IN ?", ids).Delete(&imagesystem.ImageRecord{})
	if result.Error != nil {
		return out, result.Error
	}
	out.removedRecords = int(result.RowsAffected)
	if imageType == imagesystem.ImageTypeEmoji && out.removedRecords > 0 {
		out.thumbnailFiles, out.thumbnailBytes = deleteEmojiThumbnailFiles(hashes)
		if reg := emojisystem.DefaultRegistry(); reg != nil {
			_ = reg.Reload(ctx)
		}
	}
	return out, nil
}

func deleteEmojiThumbnailFiles(hashes []string) (files int, bytes int64) {
	for _, hash := range hashes {
		hash = strings.TrimSpace(hash)
		if hash == "" {
			continue
		}
		path := emojisystem.ThumbnailCachePath(hash)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if err := os.Remove(path); err != nil {
			continue
		}
		files++
		bytes += info.Size()
	}
	return files, bytes
}

func countImageRecords(db *gorm.DB, imageType string) int64 {
	var total int64
	if err := db.Model(&imagesystem.ImageRecord{}).Where("image_type = ?", imageType).Count(&total).Error; err != nil {
		return 0
	}
	return total
}

func deleteCacheImageItemsWithRecords(
	ctx context.Context, d Deps, instanceRoot, cacheRoot, imageType string, items []cacheImageItem,
) (int, int64, int) {
	removedFiles, removedBytes, removedRecords := 0, int64(0), 0
	for _, item := range items {
		info, err := os.Stat(item.FullPath)
		if err != nil {
			continue
		}
		if err := os.Remove(item.FullPath); err != nil {
			continue
		}
		removeEmptyParentDirs(filepath.Dir(item.FullPath), cacheRoot)
		removedFiles++
		removedBytes += info.Size()
		deleted, err := d.deleteImageRecordsForFile(ctx, instanceRoot, imageType, item.FullPath)
		if err == nil {
			removedRecords += deleted.removedRecords
			removedFiles += deleted.thumbnailFiles
			removedBytes += deleted.thumbnailBytes
		}
	}
	return removedFiles, removedBytes, removedRecords
}
