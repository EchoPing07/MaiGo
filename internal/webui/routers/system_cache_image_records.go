package webuiapi

import (
	"context"
	"os"

	"MaiGo/internal/chat/image_system"
	emojisystem "MaiGo/internal/emoji_system"
)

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

func (d Deps) deleteImageRecordsForFile(ctx context.Context, root, imageType, filePath string) (int, error) {
	if d.Memory == nil {
		return 0, nil
	}
	paths := []string{filePath}
	if stored, err := imagesystem.SerializeStoredImagePath(root, filePath); err == nil {
		paths = append(paths, stored)
	}
	db := d.Memory.GetDB().WithContext(ctx)
	result := db.Where("image_type = ? AND full_path IN ?", imageType, paths).Delete(&imagesystem.ImageRecord{})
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

func deleteCacheImageItemsWithRecords(
	ctx context.Context, d Deps, root, imageType string, items []cacheImageItem,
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
		removedFiles++
		removedBytes += info.Size()
		records, err := d.deleteImageRecordsForFile(ctx, root, imageType, item.FullPath)
		if err == nil {
			removedRecords += records
		}
	}
	return removedFiles, removedBytes, removedRecords
}