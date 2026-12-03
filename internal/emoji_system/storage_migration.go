package emojisystem

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"MaiGo/internal/common/database"

	"gorm.io/gorm"
)

// MigrateEmojiDirectory imports files from the pre-v1.4.9 directory into the canonical media tree.
func MigrateEmojiDirectory(ctx context.Context, db *gorm.DB, instanceRoot string) error {
	source := filepath.Join(instanceRoot, "stickers")
	destination := filepath.Join(instanceRoot, "data", "emoji")
	entries, err := os.ReadDir(source)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		oldPath := filepath.Join(source, name)
		newPath := filepath.Join(destination, name)
		if err := copyStickerFile(oldPath, newPath); err != nil {
			return fmt.Errorf("迁移表情文件 %s: %w", name, err)
		}
		relative := "stickers/" + name
		oldPaths := []string{relative, "./" + relative, filepath.ToSlash(oldPath)}
		if err := db.WithContext(ctx).Model(&memory.EmojiRecord{}).
			Where("image_type = ? AND replace(full_path, ?, '/') IN ?", schemaImageTypeEmoji, "\\", oldPaths).
			Update("full_path", "data/emoji/"+name).Error; err != nil {
			return err
		}
		if err := os.Remove(oldPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func copyStickerFile(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(destination), ".emoji-migrate-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	digest := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, digest), in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		return err
	}
	if existing, err := os.Open(destination); err == nil {
		defer existing.Close()
		existingDigest := sha256.New()
		if _, err := io.Copy(existingDigest, existing); err != nil {
			return err
		}
		if string(existingDigest.Sum(nil)) != string(digest.Sum(nil)) {
			return fmt.Errorf("目标同名文件内容不同")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if !strings.HasPrefix(filepath.Base(out.Name()), ".emoji-migrate-") {
		return fmt.Errorf("迁移临时文件名无效")
	}
	return os.Rename(out.Name(), destination)
}
