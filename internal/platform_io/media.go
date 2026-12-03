package platformio

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

var (
	defaultMediaBaseTransport = http.DefaultTransport
	directMediaTransport      = newAdapterMediaTransport()
)

func newAdapterMediaTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{Proxy: adapterMediaProxy}
	}
	cloned := base.Clone()
	cloned.Proxy = adapterMediaProxy
	return cloned
}

func adapterMediaProxy(req *http.Request) (*url.URL, error) {
	if req != nil && req.URL != nil && IsLocalOrPrivateHost(req.URL.Hostname()) {
		return nil, nil
	}
	return http.ProxyFromEnvironment(req)
}

// IsLocalOrPrivateHost 判断主机名是否为本机环回、内网或链路本地地址，用于媒体请求直连免代理。
func IsLocalOrPrivateHost(host string) bool {
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

// AdapterMediaHTTPClient 返回用于适配器媒体下载的 HTTP 客户端：允许公网、内网与环回地址，本地/内网主机跳过环境代理。
func AdapterMediaHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport
	if transport == defaultMediaBaseTransport {
		transport = directMediaTransport
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
}

// ReadMediaStream 以固定分块缓冲流式读取媒体内容，不设人工 64 MiB 截断。
func ReadMediaStream(source io.Reader, sizeHint int64) ([]byte, error) {
	var buf bytes.Buffer
	if sizeHint > 0 {
		const maxPrealloc = 8 << 20
		if sizeHint > maxPrealloc {
			sizeHint = maxPrealloc
		}
		buf.Grow(int(sizeHint))
	}
	chunk := make([]byte, 256*1024)
	if _, err := io.CopyBuffer(&buf, source, chunk); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// SegmentMediaBase64 读取消息段的媒体内容并编码为 base64
// 数据来源优先级：段内 base64 → base64:// 引用 → http(s) 下载 → 本地文件
func SegmentMediaBase64(ctx context.Context, seg Segment) (string, error) {
	if seg.Extra != nil {
		if encoded := strings.TrimSpace(seg.Extra["base64"]); encoded != "" {
			return encoded, nil
		}
	}
	source := strings.TrimSpace(seg.URL)
	if source == "" && seg.Extra != nil {
		source = strings.TrimSpace(seg.Extra["file"])
	}
	if source == "" {
		return "", fmt.Errorf("%s 段缺少可读取的媒体内容", seg.Kind)
	}
	lower := strings.ToLower(source)
	switch {
	case strings.HasPrefix(lower, "base64://"):
		encoded := strings.TrimSpace(source[len("base64://"):])
		if encoded == "" {
			return "", fmt.Errorf("%s 段 base64 内容为空", seg.Kind)
		}
		return encoded, nil
	case strings.HasPrefix(lower, "data:image/"):
		comma := strings.Index(source, ",")
		if comma < 0 {
			return "", fmt.Errorf("%s 段 data URL 缺少数据部分", seg.Kind)
		}
		return strings.TrimSpace(source[comma+1:]), nil
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		data, err := fetchSegmentMedia(ctx, source)
		if err != nil {
			return "", err
		}
		return base64.StdEncoding.EncodeToString(data), nil
	case strings.HasPrefix(lower, "file://"):
		source = strings.TrimPrefix(source, "file://")
	}
	info, err := os.Stat(source)
	if err != nil {
		return "", fmt.Errorf("读取 %s 段文件失败: %w", seg.Kind, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("读取 %s 段文件失败: 目标不是普通文件", seg.Kind)
	}
	file, err := os.Open(source)
	if err != nil {
		return "", fmt.Errorf("读取 %s 段文件失败: %w", seg.Kind, err)
	}
	defer file.Close()
	data, err := ReadMediaStream(file, info.Size())
	if err != nil {
		return "", fmt.Errorf("读取 %s 段文件失败: %w", seg.Kind, err)
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

func fetchSegmentMedia(ctx context.Context, rawURL string) ([]byte, error) {
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("媒体地址无效: %w", err)
	}
	response, err := AdapterMediaHTTPClient(15 * time.Second).Do(request)
	if err != nil {
		return nil, fmt.Errorf("下载媒体失败: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("下载媒体失败: HTTP %d", response.StatusCode)
	}
	data, err := ReadMediaStream(response.Body, response.ContentLength)
	if err != nil {
		return nil, fmt.Errorf("读取媒体失败: %w", err)
	}
	return data, nil
}
