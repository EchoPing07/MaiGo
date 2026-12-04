package utils

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

const (
	publicHTTPResponseLimit  = 8 << 20
	publicHTTPRequestTimeout = 20 * time.Second
)

var (
	publicHTTPClientOnce       sync.Once
	publicHTTPClient           tls_client.HttpClient
	publicDirectHTTPClientOnce sync.Once
	publicDirectHTTPClient     tls_client.HttpClient
)

func getPublicHTTPClient() tls_client.HttpClient {
	publicHTTPClientOnce.Do(func() {
		publicHTTPClient = newPublicHTTPClient(publicProxyFromEnv())
	})
	return publicHTTPClient
}

func getPublicDirectHTTPClient() tls_client.HttpClient {
	publicDirectHTTPClientOnce.Do(func() {
		publicDirectHTTPClient = newPublicHTTPClient("")
	})
	return publicDirectHTTPClient
}

func newPublicHTTPClient(proxy string) tls_client.HttpClient {
	options := []tls_client.HttpClientOption{
		tls_client.WithClientProfile(profiles.Chrome_146),
		tls_client.WithDisableHttp3(),
		// 重定向由 OpenPublicHTTP 逐跳手动跟随并重新校验，底层客户端不得自动跟随
		tls_client.WithNotFollowRedirects(),
		tls_client.WithTimeoutMilliseconds(int(publicHTTPRequestTimeout / time.Millisecond)),
		tls_client.WithTransportOptions(&tls_client.TransportOptions{
			IdleConnTimeout: durationPtr(90 * time.Second),
			MaxIdleConns:    16,
		}),
	}
	if proxy != "" {
		options = append(options, tls_client.WithProxyUrl(proxy))
	}
	client, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), options...)
	if err != nil {
		panic(fmt.Sprintf("初始化公网 HTTP 客户端失败: %v", err))
	}
	return client
}

// publicProxyFromEnv 只读取常见代理环境变量，NO_PROXY 不参与判断，值或协议不支持时跳过
func publicProxyFromEnv() string {
	supported := map[string]bool{"http": true, "https": true, "socks4": true, "socks4a": true, "socks5": true, "socks5h": true}
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "HTTP_PROXY", "http_proxy"} {
		value := strings.TrimSpace(os.Getenv(key))
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err == nil && u.Host != "" && supported[strings.ToLower(u.Scheme)] {
			return value
		}
	}
	return ""
}

func durationPtr(value time.Duration) *time.Duration { return &value }

// publicHTTPClientForURL 按目标主机选择客户端
// loopback/localhost 跳过代理，对齐 net/http ProxyFromEnvironment 的本地地址语义；其他目标保持既有代理行为
func publicHTTPClientForURL(u *url.URL) tls_client.HttpClient {
	if isPublicLoopbackHost(u.Hostname()) {
		return getPublicDirectHTTPClient()
	}
	return getPublicHTTPClient()
}

// isPublicLoopbackHost 判断目标是否为 loopback IP 或 localhost
func isPublicLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ParseHTTPURL 校验外部地址只使用不带凭据的 HTTP/HTTPS
func ParseHTTPURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("仅支持不带凭据的 HTTP/HTTPS URL")
	}
	return u, nil
}

// publicRedirectLimit 对齐 Python src/files/network.py:43 的 4 次重定向上限
const publicRedirectLimit = 4

// isPublicRedirectStatus 对齐 Python download_chunks 只认的 5 个重定向状态码
func isPublicRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// OpenPublicHTTP 发起公网 GET 请求并保留响应流，调用方必须关闭 Body
// 重定向逐跳手动跟随，每跳都重新走 ParseHTTPURL 与客户端选择，对齐 Python download_chunks 的逐次校验语义
func OpenPublicHTTP(ctx context.Context, rawURL string) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	u, err := ParseHTTPURL(rawURL)
	if err != nil {
		return nil, err
	}
	for redirect := 0; ; redirect++ {
		resp, err := openPublicHTTPOnce(ctx, u)
		if err != nil {
			return nil, err
		}
		if !isPublicRedirectStatus(resp.StatusCode) {
			return resp, nil
		}
		location := strings.TrimSpace(resp.Header.Get("Location"))
		_ = resp.Body.Close()
		if redirect == publicRedirectLimit-1 || location == "" {
			return nil, fmt.Errorf("公网请求重定向过多或缺少目标")
		}
		target, err := u.Parse(location)
		if err != nil {
			return nil, fmt.Errorf("公网请求重定向目标无效")
		}
		next, err := ParseHTTPURL(target.String())
		if err != nil {
			return nil, fmt.Errorf("公网请求重定向目标无效: %w", err)
		}
		u = next
	}
}

// openPublicHTTPOnce 发起单跳请求，含既有的一次重试与 429/503 退避
func openPublicHTTPOnce(ctx context.Context, u *url.URL) (*http.Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		applyPublicHeaders(req)
		resp, err := publicHTTPClientForURL(u).Do(req)
		if err != nil {
			if attempt == 0 && ctx.Err() == nil && waitRetry(ctx, retryDelay(nil)) == nil {
				continue
			}
			return nil, err
		}
		wrapped := wrapPublicResponse(resp)
		if encoding := strings.TrimSpace(wrapped.Header.Get("Content-Encoding")); !wrapped.Uncompressed && encoding != "" && !strings.EqualFold(encoding, "identity") {
			_ = wrapped.Body.Close()
			return nil, fmt.Errorf("不支持的响应压缩编码: %s", encoding)
		}
		if wrapped.Uncompressed {
			// 库只负责一层自动解压；若压缩头里还剩多层编码，宁可报错也不要静默漏解
			codings := strings.Split(strings.Join(wrapped.Header.Values("Content-Encoding"), ","), ",")
			remaining := 0
			for _, coding := range codings {
				coding = strings.ToLower(strings.TrimSpace(coding))
				if coding != "" && coding != "identity" {
					remaining++
				}
			}
			if remaining > 1 {
				_ = wrapped.Body.Close()
				return nil, fmt.Errorf("不支持的响应压缩编码: %s", wrapped.Header.Get("Content-Encoding"))
			}
			wrapped.Header.Del("Content-Encoding")
			wrapped.Header.Del("Content-Length")
			wrapped.ContentLength = -1
		}
		if wrapped.StatusCode == http.StatusTooManyRequests || wrapped.StatusCode == http.StatusServiceUnavailable {
			if attempt == 0 {
				delay := retryDelay(wrapped)
				_ = wrapped.Body.Close()
				if err := waitRetry(ctx, delay); err != nil {
					// 退避期间上下文已取消时返回真实取消原因，不再伪装成 HTTP 失败
					return nil, err
				}
				continue
			}
		}
		// 重定向状态原样交给 OpenPublicHTTP 逐跳处理，其余非 2xx 仍按失败返回
		if isPublicRedirectStatus(wrapped.StatusCode) {
			return wrapped, nil
		}
		if wrapped.StatusCode < 200 || wrapped.StatusCode >= 300 {
			_ = wrapped.Body.Close()
			return nil, fmt.Errorf("公网请求失败：HTTP %d", wrapped.StatusCode)
		}
		return wrapped, nil
	}
	return nil, fmt.Errorf("公网请求失败")
}

// wrapPublicResponse 把 fhttp 响应转成标准库响应，保持现有调用方不变
func wrapPublicResponse(resp *fhttp.Response) *http.Response {
	result := &http.Response{
		Status:        resp.Status,
		StatusCode:    resp.StatusCode,
		Proto:         resp.Proto,
		ProtoMajor:    resp.ProtoMajor,
		ProtoMinor:    resp.ProtoMinor,
		Header:        http.Header(resp.Header),
		Body:          resp.Body,
		ContentLength: resp.ContentLength,
		Uncompressed:  resp.Uncompressed,
	}
	requestURL := &url.URL{}
	if resp.Request != nil && resp.Request.URL != nil {
		requestURL = resp.Request.URL
	}
	result.Request = &http.Request{URL: requestURL}
	return result
}

// applyPublicHeaders 设置浏览器风格的请求头，并按发送顺序登记 header order
func applyPublicHeaders(req *fhttp.Request) {
	headers := req.Header
	headers.Append("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36")
	headers.Append("Accept", "text/html,application/xhtml+xml,application/xml,application/json;q=0.9,image/avif,image/webp,*/*;q=0.8")
	headers.Append("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.7")
	headers.Append("Cache-Control", "max-age=0")
	headers.Append("Upgrade-Insecure-Requests", "1")
	headers.Append("Sec-Fetch-Dest", "document")
	headers.Append("Sec-Fetch-Mode", "navigate")
	headers.Append("Sec-Fetch-Site", "none")
	headers.Append("Sec-Fetch-User", "?1")
	headers.Append("sec-ch-ua", `"Chromium";v="146", "Not(A:Brand";v="24", "Google Chrome";v="146"`)
	headers.Append("sec-ch-ua-mobile", "?0")
	headers.Append("sec-ch-ua-platform", `"Windows"`)
}

func retryDelay(resp *http.Response) time.Duration {
	if resp != nil {
		value := strings.TrimSpace(resp.Header.Get("Retry-After"))
		if seconds, err := strconv.ParseUint(value, 10, 64); err == nil && seconds <= 20 {
			return time.Duration(seconds) * time.Second
		}
		if until, err := http.ParseTime(value); err == nil {
			if wait := time.Until(until); wait > 0 && wait <= publicHTTPRequestTimeout {
				return wait
			}
		}
	}
	return 1200 * time.Millisecond
}

func waitRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
