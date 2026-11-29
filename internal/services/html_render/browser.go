package htmlrender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	"go.uber.org/zap"
)

type browserInstance struct {
	ctx       context.Context
	close     func()
	remote    bool
	userAgent string
	users     int
}

func (b *browserInstance) alive() bool {
	select {
	case <-b.ctx.Done():
		return false
	case <-chromedp.FromContext(b.ctx).Browser.LostConnection:
		return false
	default:
		return true
	}
}

func (s *Service) openBrowser(ctx context.Context, cfg Config) (*browserInstance, error) {
	startupTimeout := seconds(cfg.StartupTimeoutSec)
	if endpoint := strings.TrimSpace(cfg.BrowserWsEndpoint); endpoint != "" {
		b, err := connectBrowser(ctx, endpoint, startupTimeout)
		if err == nil {
			return b, nil
		}
		zap.L().Warn("连接现有浏览器失败，将回退为本地启动", zap.Error(err))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	executable := findSystemBrowser(s.instanceDir, cfg.ExecutablePath)
	var managedSource string
	if executable == "" {
		var err error
		executable, managedSource, err = s.managedBrowser(ctx, cfg)
		if err != nil {
			return nil, err
		}
	}
	opts := slices.Clone(chromedp.DefaultExecAllocatorOptions[:])
	if !cfg.Headless {
		opts = append(opts, chromedp.VisibleWindow)
	}
	opts = append(opts, chromedp.ExecPath(executable), chromedp.WSURLReadTimeout(startupTimeout))
	for _, arg := range cfg.LaunchArgs {
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if name == "" {
			continue
		}
		if hasValue {
			opts = append(opts, chromedp.Flag(name, value))
		} else {
			opts = append(opts, chromedp.Flag(name, true))
		}
	}
	start, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	alloc, stopAlloc := chromedp.NewExecAllocator(context.Background(), opts...)
	b, err := startBrowser(start, alloc, stopAlloc, false)
	if err != nil {
		return nil, fmt.Errorf("启动本地浏览器失败: %w", err)
	}
	if managedSource != "" {
		s.recordManagedBrowser(cfg, managedSource)
	}
	return b, nil
}

func connectBrowser(ctx context.Context, endpoint string, timeout time.Duration) (*browserInstance, error) {
	start, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ws, err := browserWebSocket(start, endpoint)
	if err != nil {
		return nil, err
	}
	if err := start.Err(); err != nil {
		return nil, err
	}
	remaining, _ := start.Deadline()
	alloc, stopAlloc := remote.NewAllocator(context.Background(), ws, remote.NoModifyURL, remote.WithDialTimeout(time.Until(remaining)))
	return startBrowser(start, alloc, stopAlloc, true)
}

func browserWebSocket(ctx context.Context, endpoint string) (string, error) {
	address, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	switch address.Scheme {
	case "ws", "wss":
		return endpoint, nil
	case "http", "https":
		address.Path = strings.TrimRight(address.Path, "/") + "/json/version"
		address.RawPath = ""
	default:
		return "", errors.New("浏览器调试地址必须使用 HTTP 或 WebSocket")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return "", err
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("浏览器调试接口返回 HTTP %d", response.StatusCode)
	}
	var debugger struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&debugger); err != nil {
		return "", err
	}
	ws, err := url.Parse(debugger.WebSocketDebuggerURL)
	if err != nil || (ws.Scheme != "ws" && ws.Scheme != "wss") || ws.Host == "" {
		return "", errors.New("浏览器调试接口未返回有效 WebSocket 地址")
	}
	return ws.String(), nil
}

func startBrowser(start, alloc context.Context, stopAlloc context.CancelFunc, isRemote bool) (*browserInstance, error) {
	ctx, stopBrowser := chromedp.NewContext(alloc, chromedp.WithErrorf(func(format string, args ...any) {
		zap.L().Sugar().Debugf(format, args...)
	}))
	stop := context.AfterFunc(start, stopBrowser)
	var userAgent string
	err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, _ *chromedp.Target) error {
		version, err := cdp.Call(ctx, chromedp.FromContext(ctx).Browser, browser.GetVersion, cdp.Empty{})
		userAgent = version.UserAgent
		return err
	}))
	if !stop() {
		err = errors.Join(err, start.Err())
	}
	if err != nil {
		stopBrowser()
		stopAlloc()
		return nil, err
	}
	closeBrowser := func() {
		if !isRemote {
			shutdown, cancel := context.WithTimeout(ctx, 2*time.Second)
			_ = chromedp.Cancel(shutdown)
			cancel()
		}
		stopBrowser()
		stopAlloc()
	}
	return &browserInstance{ctx: ctx, close: closeBrowser, remote: isRemote, userAgent: userAgent}, nil
}

func findSystemBrowser(instanceDir, configured string) string {
	if path := browserPath(instanceDir, configured); isBrowserFile(path) {
		return path
	}
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "microsoft-edge", "msedge"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	var paths []string
	switch runtime.GOOS {
	case "windows":
		paths = []string{
			"C:/Program Files/Google/Chrome/Application/chrome.exe",
			"C:/Program Files (x86)/Google/Chrome/Application/chrome.exe",
			"C:/Program Files/Microsoft/Edge/Application/msedge.exe",
			"C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe",
		}
	case "darwin":
		paths = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		}
	}
	for _, path := range paths {
		if isBrowserFile(path) {
			return path
		}
	}
	return ""
}

func isBrowserFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
