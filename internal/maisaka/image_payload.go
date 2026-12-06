package maisaka

import (
	"encoding/base64"
	"net/http"
	"strings"

	"MaiGo/internal/common/media"
)

// DeferredMediaMarkerPrefix 惰性图片占位前缀，与 runtime deferred-media 主链路一致
const DeferredMediaMarkerPrefix = media.DeferredImagePrefix

// ImageComponentPayload 解析图片组件的可发送内容；deferred-media 路径在此读盘编码，URL/哈希等无法内联的引用返回 false
func ImageComponentPayload(component ImageComponent) (string, string, bool) {
	ref := strings.TrimSpace(component.MediaRef)
	if ref == "" {
		return "", "", false
	}
	if strings.HasPrefix(ref, DeferredMediaMarkerPrefix) {
		raw, ok := media.ReadDeferredImage(ref)
		if !ok {
			return "", "", false
		}
		mime := normalizeImageMIME(strings.TrimSpace(component.Format))
		if !strings.HasPrefix(mime, "image/") {
			mime = strings.TrimSpace(http.DetectContentType(raw))
		}
		if !strings.HasPrefix(mime, "image/") {
			mime = "image/png"
		}
		return base64.StdEncoding.EncodeToString(raw), mime, true
	}
	mimeHint := ""
	if strings.HasPrefix(ref, "data:") {
		comma := strings.Index(ref, ",")
		if comma < 0 {
			return "", "", false
		}
		metadata := ref[len("data:"):comma]
		if !strings.Contains(strings.ToLower(metadata), ";base64") {
			return "", "", false
		}
		mimeHint = strings.TrimSpace(strings.Split(metadata, ";")[0])
		ref = ref[comma+1:]
	}
	if isStrictStdBase64(ref) {
		prefixLen := len(ref)
		if prefixLen > base64SniffPrefixChars {
			prefixLen = base64SniffPrefixChars
		}
		var headSrc [base64SniffPrefixChars]byte
		copy(headSrc[:prefixLen], ref[:prefixLen])
		var headDst [base64SniffDecodedBytes]byte
		n, err := base64.StdEncoding.Decode(headDst[:], headSrc[:prefixLen])
		if err != nil || n == 0 {
			return "", "", false
		}
		mime := strings.TrimSpace(http.DetectContentType(headDst[:n]))
		if !strings.HasPrefix(mime, "image/") {
			mime = normalizeImageMIME(mimeHint)
		}
		if !strings.HasPrefix(mime, "image/") {
			return "", "", false
		}
		return ref, mime, true
	}
	raw, encoding := decodeImageBase64WithEncoding(ref)
	if encoding == nil {
		return "", "", false
	}
	mime := strings.TrimSpace(http.DetectContentType(raw))
	if !strings.HasPrefix(mime, "image/") {
		mime = normalizeImageMIME(mimeHint)
	}
	if !strings.HasPrefix(mime, "image/") {
		return "", "", false
	}
	return base64.StdEncoding.EncodeToString(raw), mime, true
}

const (
	// http.DetectContentType 最多读取前 512 字节，对应 684 个 base64 字符（解码后 513 字节）
	base64SniffPrefixChars  = 684
	base64SniffDecodedBytes = 513
)

var stdBase64BodyTable = func() [256]bool {
	var table [256]bool
	for c := 'A'; c <= 'Z'; c++ {
		table[c] = true
	}
	for c := 'a'; c <= 'z'; c++ {
		table[c] = true
	}
	for c := '0'; c <= '9'; c++ {
		table[c] = true
	}
	table['+'] = true
	table['/'] = true
	return table
}()

func isStrictStdBase64(value string) bool {
	n := len(value)
	if n < 4 || n%4 != 0 {
		return false
	}
	for i := 0; i < n-4; i++ {
		if !stdBase64BodyTable[value[i]] {
			return false
		}
	}
	var tailSrc [4]byte
	copy(tailSrc[:], value[n-4:])
	var tailDst [3]byte
	decoded, err := base64.StdEncoding.Strict().Decode(tailDst[:], tailSrc[:])
	return err == nil && decoded > 0
}

func decodeImageBase64(value string) ([]byte, bool) {
	raw, encoding := decodeImageBase64WithEncoding(value)
	return raw, encoding != nil
}

func decodeImageBase64WithEncoding(value string) ([]byte, *base64.Encoding) {
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	raw := make([]byte, base64.RawStdEncoding.DecodedLen(len(value)))
	for _, encoding := range encodings {
		n, err := encoding.Decode(raw, []byte(value))
		if err == nil && n > 0 {
			return raw[:n], encoding
		}
	}
	return nil, nil
}

func referenceContextImages(directory string, images []ImageComponent) []ImageComponent {
	if directory == "" {
		return images
	}
	var out []ImageComponent
	for i, image := range images {
		ref := strings.TrimSpace(image.MediaRef)
		if len(ref) < 32 || strings.HasPrefix(ref, DeferredMediaMarkerPrefix) ||
			strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://") {
			continue
		}
		if strings.HasPrefix(ref, "data:") {
			headers, content, ok := strings.Cut(ref, ",")
			if !ok || !strings.Contains(strings.ToLower(headers), ";base64") {
				continue
			}
			ref = content
		}
		raw, ok := decodeImageBase64(ref)
		if !ok {
			continue
		}
		mime := http.DetectContentType(raw)
		if !strings.HasPrefix(mime, "image/") {
			continue
		}
		ref, ok = media.StoreDeferredImage(directory, raw)
		if !ok {
			continue
		}
		if out == nil {
			out = append([]ImageComponent(nil), images...)
		}
		image.MediaRef = ref
		image.Format = mime
		out[i] = image
	}
	if out == nil {
		return images
	}
	return out
}

func normalizeImageMIME(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	if strings.Contains(value, "/") {
		if strings.HasPrefix(value, "image/") {
			return value
		}
		return ""
	}
	switch value {
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "bmp":
		return "image/bmp"
	case "tiff", "tif":
		return "image/tiff"
	default:
		return ""
	}
}
