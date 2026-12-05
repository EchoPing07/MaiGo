package snowluma

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"

	"MaiGo/internal/platform_io"
)

func (r *Router) resolveInboundImages(ctx context.Context, message map[string]any) {
	segments := segmentItems(message["raw_message"])
	for _, item := range segments {
		segment := asMap(item)
		kind := asString(segment["type"])
		if kind != "image" && kind != "emoji" {
			continue
		}
		data := asMap(segment["data"])
		if data == nil {
			continue
		}
		image, encoded := inboundImageBytes(ctx, data, asString(segment["binary_data_base64"]))
		if len(image) == 0 {
			file := firstNonEmpty(asString(data["file"]), asString(data["file_id"]))
			if file != "" {
				detail, err := r.query.GetImage(ctx, file)
				if err == nil {
					image, encoded = inboundImageBytes(ctx, detail, "")
				}
			}
		}
		if len(image) == 0 {
			zap.L().Warn("SnowLuma 入站图片无法取到字节", zap.String("message_id", asString(message["message_id"])), zap.String("kind", kind))
			continue
		}
		sum := sha256.Sum256(image)
		segment["data"] = ""
		segment["hash"] = hex.EncodeToString(sum[:])
		if encoded == "" {
			encoded = base64.StdEncoding.EncodeToString(image)
		}
		segment["binary_data_base64"] = encoded
	}
}

func inboundImageBytes(ctx context.Context, data map[string]any, inline string) ([]byte, string) {
	for _, encoded := range []string{inline, asString(data["binary_data_base64"]), asString(data["base64"])} {
		if image, canonical := decodeInboundImagePayload(encoded); len(image) > 0 {
			return image, canonical
		}
	}
	for _, ref := range []string{asString(data["file"]), asString(data["url"])} {
		if strings.HasPrefix(ref, "base64://") || strings.HasPrefix(ref, "data:image/") {
			if image, canonical := decodeInboundImagePayload(ref); len(image) > 0 {
				return image, canonical
			}
			continue
		}
		if image := readInboundImage(ctx, ref); len(image) > 0 {
			return image, ""
		}
	}
	return nil, ""
}

func decodeInboundImagePayload(encoded string) ([]byte, string) {
	encoded = strings.TrimPrefix(encoded, "base64://")
	if strings.HasPrefix(encoded, "data:image/") {
		_, encoded, _ = strings.Cut(encoded, ";base64,")
	}
	image, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || !strings.HasPrefix(http.DetectContentType(image), "image/") {
		return nil, ""
	}
	if strings.ContainsAny(encoded, "\r\n") {
		return image, ""
	}
	var tail [3]byte
	if _, err := base64.StdEncoding.Strict().Decode(tail[:], []byte(encoded[len(encoded)-4:])); err != nil {
		return image, ""
	}
	return image, encoded
}

func readInboundImage(ctx context.Context, ref string) []byte {
	if strings.HasPrefix(ref, "base64://") || strings.HasPrefix(ref, "data:image/") {
		image, _ := decodeInboundImagePayload(ref)
		return image
	}
	image := readInboundMedia(ctx, ref)
	if !strings.HasPrefix(http.DetectContentType(image), "image/") {
		return nil
	}
	return image
}

func readInboundMedia(ctx context.Context, ref string) []byte {
	if ref == "" {
		return nil
	}
	if encoded, ok := strings.CutPrefix(ref, "base64://"); ok {
		data, _ := base64.StdEncoding.DecodeString(encoded)
		return data
	}
	var (
		source   io.ReadCloser
		sizeHint int64
	)
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		downloadCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(downloadCtx, http.MethodGet, ref, nil)
		if err != nil {
			return nil
		}
		response, err := platformio.AdapterMediaHTTPClient(15 * time.Second).Do(request)
		if err != nil {
			return nil
		}
		if response.StatusCode != http.StatusOK {
			_ = response.Body.Close()
			return nil
		}
		source = response.Body
		sizeHint = response.ContentLength
	} else {
		ref = strings.TrimPrefix(ref, "file://")
		info, err := os.Stat(ref)
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		file, err := os.Open(ref)
		if err != nil {
			return nil
		}
		source = file
		sizeHint = info.Size()
	}
	defer source.Close()
	data, err := platformio.ReadMediaStream(source, sizeHint)
	if err != nil {
		return nil
	}
	return data
}
