package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"

	"golang.org/x/image/webp"
)

// EncodeWebP 把图像编码为 WebP；CGO 构建走系统 libwebp，非 CGO/race 构建回退纯 Go 实现。
func EncodeWebP(w io.Writer, img image.Image, quality float32) error {
	return encodeWebP(w, img, quality)
}

// DecodeAnimatedWebP 解码动图 WebP 的全部合成帧与每帧时长（毫秒）。
func DecodeAnimatedWebP(data []byte) ([]image.Image, []int, error) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil, nil, fmt.Errorf("无效的 WebP 容器头")
	}
	var canvasW, canvasH int
	var bg color.NRGBA
	type rawFrame struct {
		x, y, w, h int
		delayMS    int
		dispose    bool
		noBlend    bool
		payload    []byte
	}
	var frames []rawFrame
	for rest := data[12:]; len(rest) >= 8; {
		tag := string(rest[:4])
		size := uint64(binary.LittleEndian.Uint32(rest[4:8]))
		end := 8 + size + size%2
		if end > uint64(len(rest)) {
			return nil, nil, fmt.Errorf("WebP 块长度越界")
		}
		chunk := rest[8 : 8+size]
		switch tag {
		case "VP8X":
			if len(chunk) < 10 {
				return nil, nil, fmt.Errorf("WebP VP8X 块长度无效")
			}
			canvasW = int(leUint24(chunk[4:7])) + 1
			canvasH = int(leUint24(chunk[7:10])) + 1
		case "ANIM":
			if len(chunk) >= 4 {
				bg = color.NRGBA{B: chunk[0], G: chunk[1], R: chunk[2], A: chunk[3]}
			}
		case "ANMF":
			if len(chunk) < 16 {
				return nil, nil, fmt.Errorf("WebP ANMF 块长度无效")
			}
			flags := chunk[15]
			frames = append(frames, rawFrame{
				x:       int(leUint24(chunk[0:3])) * 2,
				y:       int(leUint24(chunk[3:6])) * 2,
				w:       int(leUint24(chunk[6:9])) + 1,
				h:       int(leUint24(chunk[9:12])) + 1,
				delayMS: int(leUint24(chunk[12:15])),
				dispose: (flags & 1) != 0,
				noBlend: (flags & 2) != 0,
				payload: chunk[16:],
			})
		}
		rest = rest[end:]
	}
	if canvasW <= 0 || canvasH <= 0 || len(frames) == 0 {
		return nil, nil, fmt.Errorf("WebP 缺少动画画布或帧数据")
	}

	canvas := image.NewNRGBA(image.Rect(0, 0, canvasW, canvasH))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(bg), image.Point{}, draw.Src)

	images := make([]image.Image, 0, len(frames))
	delays := make([]int, 0, len(frames))
	for _, f := range frames {
		decoded, err := decodeWebPSubframe(f.payload, f.w, f.h)
		if err != nil {
			return nil, nil, err
		}
		rect := image.Rect(f.x, f.y, f.x+decoded.Bounds().Dx(), f.y+decoded.Bounds().Dy())
		op := draw.Over
		if f.noBlend {
			op = draw.Src
		}
		draw.Draw(canvas, rect, decoded, decoded.Bounds().Min, op)

		snap := image.NewNRGBA(canvas.Bounds())
		copy(snap.Pix, canvas.Pix)
		images = append(images, snap)
		delays = append(delays, f.delayMS)

		if f.dispose {
			draw.Draw(canvas, rect, image.NewUniform(bg), image.Point{}, draw.Src)
		}
	}
	return images, delays, nil
}

func decodeWebPSubframe(sub []byte, width, height int) (image.Image, error) {
	hasAlpha := false
	for rest := sub; len(rest) >= 8; {
		size := uint64(binary.LittleEndian.Uint32(rest[4:8]))
		end := 8 + size + size%2
		if end > uint64(len(rest)) {
			break
		}
		if string(rest[:4]) == "ALPH" {
			hasAlpha = true
			break
		}
		rest = rest[end:]
	}
	var buf bytes.Buffer
	if hasAlpha {
		// 带 ALPH 块时补齐 VP8X 头，供 x/image/webp 识别透明通道。
		bodyLen := 4 + 18 + len(sub)
		buf.Grow(8 + bodyLen)
		buf.WriteString("RIFF")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(bodyLen))
		buf.WriteString("WEBP")
		buf.WriteString("VP8X")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(10))
		var vp8x [10]byte
		vp8x[0] = 0x10 // Alpha bit
		putLEUint24(vp8x[4:7], uint32(width-1))
		putLEUint24(vp8x[7:10], uint32(height-1))
		buf.Write(vp8x[:])
		buf.Write(sub)
	} else {
		bodyLen := 4 + len(sub)
		buf.Grow(8 + bodyLen)
		buf.WriteString("RIFF")
		_ = binary.Write(&buf, binary.LittleEndian, uint32(bodyLen))
		buf.WriteString("WEBP")
		buf.Write(sub)
	}
	return webp.Decode(&buf)
}

func leUint24(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
}

func putLEUint24(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
}
