package capabilities

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"MaiGo/internal/chat/image_system/schema"
)

const maxCatalogImageBytes = ((16 << 20) - 65536) / 4 * 3

var MediaCatalogCapabilities = []string{
	"emoji.list", "emoji.get_by_hash", "emoji.get_by_path", "emoji.get_relative_path",
	"image.list", "image.get_by_hash", "image.get_by_path", "image.get_relative_path",
}

func MakeMediaCatalogHandler(deps HostCapabilityDeps) CapabilityHandler {
	return func(ctx context.Context, _, capability string, args map[string]any) (any, error) {
		if deps.Memory == nil {
			return pluginPortNotWired(capability), nil
		}
		namespace, op, _ := strings.Cut(capability, ".")
		kind, folder := schema.ImageTypeImage, "data/images"
		if namespace == "emoji" {
			kind, folder = schema.ImageTypeEmoji, "data/emoji"
		}
		root, err := filepath.Abs(deps.Memory.InstanceRoot())
		if err != nil {
			return nil, err
		}
		query := deps.Memory.GetDB().WithContext(ctx).Model(&schema.ImageRecord{}).
			Select("id, image_hash, substr(description, 1, 4096) AS description, full_path").
			Where("image_type = ? AND no_file_flag = ?", kind, false).Order("id ASC")
		if namespace == "emoji" {
			query = query.Where("is_registered = ? AND is_banned = ?", true, false)
		}
		if op == "list" {
			cursor, ok := mediaInteger(args, "cursor", 0)
			if !ok || cursor < 0 {
				return capabilityFailure("cursor 必须是非负的 SQLite 整数"), nil
			}
			limit, ok := mediaInteger(args, "limit", 100)
			if !ok || limit < 1 || limit > 100 {
				return capabilityFailure("limit 必须是 1 到 100 的整数"), nil
			}
			var rows []schema.ImageRecord
			if err := query.Where("id > ?", cursor).Limit(int(limit) + 1).Find(&rows).Error; err != nil {
				return nil, err
			}
			var next any
			if int64(len(rows)) > limit {
				rows = rows[:limit]
				next = rows[len(rows)-1].ID
			}
			items := make([]map[string]any, 0, len(rows))
			for _, row := range rows {
				relative, err := mediaRelativePath(root, folder, row.FullPath)
				if err != nil {
					return capabilityFailure("%s", err), nil
				}
				items = append(items, mediaMetadata(namespace, relative, row))
			}
			key := "images"
			if namespace == "emoji" {
				key = "emojis"
			}
			return map[string]any{"success": true, key: items, "count": len(items), "next_cursor": next}, nil
		}
		if op == "get_by_path" {
			raw, _ := args["relative_path"].(string)
			raw = strings.ReplaceAll(raw, "\\", "/")
			if strings.HasPrefix(raw, "/") || strings.Contains(raw, ":") {
				return capabilityFailure("请提供实例相对路径 relative_path"), nil
			}
			relative, err := mediaRelativePath(root, folder, raw)
			if err != nil {
				return capabilityFailure("%s", err), nil
			}
			absolute := filepath.ToSlash(filepath.Join(root, filepath.FromSlash(relative)))
			query = query.Where("replace(full_path, ?, '/') IN ?", "\\", []string{relative, "./" + relative, absolute})
		} else {
			hash, _ := args["hash"].(string)
			hash = strings.ToLower(strings.TrimSpace(hash))
			if hash == "" {
				return capabilityFailure("缺少图片 hash"), nil
			}
			query = query.Where("image_hash = ?", hash)
		}
		key := namespace
		if op == "get_relative_path" {
			key = "relative_path"
		}
		result := map[string]any{"success": true, key: nil}
		var rows []schema.ImageRecord
		if err := query.Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
			return result, err
		}
		relative, err := mediaRelativePath(root, folder, rows[0].FullPath)
		if err != nil {
			return capabilityFailure("%s", err), nil
		}
		if op == "get_relative_path" {
			result[key] = relative
			return result, nil
		}
		sandbox, err := os.OpenRoot(root)
		if err != nil {
			return nil, err
		}
		defer sandbox.Close()
		mediaRoot, err := sandbox.OpenRoot(filepath.FromSlash(folder))
		if os.IsNotExist(err) {
			return result, nil
		}
		if err != nil {
			return nil, err
		}
		defer mediaRoot.Close()
		file, err := mediaRoot.Open(filepath.FromSlash(strings.TrimPrefix(relative, folder+"/")))
		if os.IsNotExist(err) {
			return result, nil
		}
		if err != nil {
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return capabilityFailure("媒体资源不是普通文件"), nil
		}
		raw, err := io.ReadAll(io.LimitReader(file, maxCatalogImageBytes+1))
		if err != nil {
			return nil, err
		}
		if len(raw) > maxCatalogImageBytes {
			return capabilityFailure("单张图片编码后超出插件 RPC 单帧预算"), nil
		}
		item := mediaMetadata(namespace, relative, rows[0])
		item["base64"] = base64.StdEncoding.EncodeToString(raw)
		result[key] = item
		return result, nil
	}
}

func mediaMetadata(namespace, relative string, row schema.ImageRecord) map[string]any {
	item := map[string]any{"hash": row.ImageHash, "description": row.Description, "relative_path": relative}
	if namespace == "emoji" {
		item["emotion"] = row.Description
	}
	return item
}

func mediaRelativePath(root, folder, raw string) (string, error) {
	raw = strings.ReplaceAll(raw, "\\", "/")
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", fmt.Errorf("文件不在对应的媒体目录内")
		}
	}
	path := filepath.FromSlash(raw)
	if filepath.IsAbs(path) {
		var err error
		path, err = filepath.Rel(root, path)
		if err != nil {
			return "", err
		}
	}
	relative := filepath.ToSlash(filepath.Clean(path))
	if !strings.HasPrefix(relative, folder+"/") || !fs.ValidPath(relative) || strings.Contains(relative, ":") {
		return "", fmt.Errorf("文件不在对应的媒体目录内")
	}
	return relative, nil
}

func mediaInteger(args map[string]any, key string, fallback int64) (int64, bool) {
	raw, ok := args[key]
	if !ok {
		return fallback, true
	}
	switch value := raw.(type) {
	case int:
		return int64(value), true
	case int64:
		return value, true
	case json.Number:
		n, err := value.Int64()
		return n, err == nil
	case float64:
		return int64(value), value >= 0 && value < float64(math.MaxInt64) && value == math.Trunc(value)
	default:
		return 0, false
	}
}
