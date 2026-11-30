package snowluma

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/rolandhe/silk-go/pkg/silksdk"
)

var silkMagicPrefixes = [][]byte{
	[]byte("#!SILK_V3"),
	{0x02, '#', '!', 'S', 'I', 'L', 'K', '_', 'V', '3'},
}

// IsSilkVoiceBinary 按 magic 头判断 silk
func IsSilkVoiceBinary(data []byte) bool {
	for _, prefix := range silkMagicPrefixes {
		if bytes.HasPrefix(data, prefix) {
			return true
		}
	}
	return false
}

func transcodeSilkVoice(ctx context.Context, data []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		root := strings.TrimSpace(os.Getenv("MAIBOT_PLUGIN_PROJECT_ROOT"))
		if root != "" {
			matches, _ := filepath.Glob(filepath.Join(root, "imageio_ffmpeg", "binaries", "ffmpeg-*"))
			if len(matches) == 1 {
				ffmpeg = matches[0]
			}
		}
		if ffmpeg == "" {
			return nil, fmt.Errorf("语音转码需要 FFmpeg")
		}
	}
	pcm := boundedVoiceBuffer{ctx: ctx}
	if err := silksdk.Decode(silksdk.DecodeOptions{
		Input: bytes.NewReader(data), Output: &pcm, SampleRate: 24000,
	}); err != nil {
		return nil, err
	}
	if pcm.Len() == 0 {
		return nil, fmt.Errorf("SILK 语音解码结果为空")
	}
	command := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "s16le", "-ar", "24000", "-ac", "1", "-i", "pipe:0", "-f", "mp3", "pipe:1")
	command.Stdin = &pcm.Buffer
	return command.Output()
}

type boundedVoiceBuffer struct {
	bytes.Buffer
	ctx context.Context
}

func (b *boundedVoiceBuffer) Write(data []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if b.Len()+len(data) > 24<<20 {
		return 0, fmt.Errorf("解码后的 SILK 语音超过大小限制")
	}
	return b.Buffer.Write(data)
}

// VoicePlaceholder 对齐 Python 依赖缺失时的降级文本
func VoicePlaceholder() string {
	return "[voice]"
}

func (r *Router) resolveInboundVoice(ctx context.Context, segment map[string]any) map[string]any {
	info := asMap(segment["data"])
	file, id := asString(info["file"]), asString(info["file_id"])
	profile := r.profile.Profile()
	var voice []byte
	if (file != "" || id != "") && r.query != nil {
		detail, _ := r.query.GetRecordDetail(ctx, file, id, profile.RecordOutFormat)
		if encoded := asString(detail["base64"]); encoded != "" {
			voice, _ = base64.StdEncoding.DecodeString(encoded)
		}
		if len(voice) == 0 {
			voice = readInboundMedia(ctx, asString(detail["file"]))
		}
	}
	if len(voice) == 0 {
		voice = readInboundMedia(ctx, firstNonEmpty(asString(info["url"]), file))
	}
	if profile.TranscodeSilkVoice && IsSilkVoiceBinary(voice) {
		voice, _ = transcodeSilkVoice(ctx, voice)
	}
	if len(voice) == 0 {
		return buildTextSegment(VoicePlaceholder())
	}
	return map[string]any{
		"type": "voice", "data": "", "hash": fmt.Sprintf("%x", sha256.Sum256(voice)),
		"binary_data_base64": base64.StdEncoding.EncodeToString(voice),
	}
}
