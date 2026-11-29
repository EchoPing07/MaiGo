package htmlrender

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const (
	playwrightVersion = "1.58.0"
	chromiumRevision  = "1208"
	chromiumVersion   = "145.0.7632.6"
)

// ErrBrowserNotFound indicates that no local or managed browser is available.
var ErrBrowserNotFound = errors.New("未找到可用浏览器，且已禁用自动下载 Chromium")

type browserArchive struct {
	dir        string
	executable string
	url        string
}

func managedChromium(headless bool) (browserArchive, error) {
	dir, binary := "chromium-"+chromiumRevision, "chrome"
	if headless {
		dir, binary = "chromium_headless_shell-"+chromiumRevision, "chrome-headless-shell"
	}
	var platform string
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64", "windows/arm64", "windows/386":
		platform = "win64"
	case "linux/amd64":
		platform = "linux64"
	case "linux/arm64":
		archiveName, executable := "chromium-linux-arm64.zip", "chrome"
		if headless {
			archiveName, executable = "chromium-headless-shell-linux-arm64.zip", "headless_shell"
		}
		url := "https://cdn.playwright.dev/builds/chromium/" + chromiumRevision + "/" + archiveName
		return browserArchive{dir, "chrome-linux/" + executable, url}, nil
	case "darwin/amd64":
		platform = "mac-x64"
	case "darwin/arm64":
		platform = "mac-arm64"
	default:
		return browserArchive{}, fmt.Errorf("当前平台 %s/%s 无托管 Chromium，请安装系统浏览器或配置浏览器调试地址", runtime.GOOS, runtime.GOARCH)
	}

	folder := binary + "-" + platform
	url := "https://cdn.playwright.dev/chrome-for-testing-public/" + chromiumVersion + "/" + platform + "/" + folder + ".zip"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	} else if runtime.GOOS == "darwin" && !headless {
		binary = "Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing"
	}
	return browserArchive{dir, folder + "/" + binary, url}, nil
}

func (s *Service) managedBrowser(ctx context.Context, cfg Config) (string, string, error) {
	archive, err := managedChromium(cfg.Headless)
	if err != nil {
		return "", "", err
	}
	cache := s.browserCache(cfg)
	dir := filepath.Join(cache, archive.dir)
	executable := filepath.Join(dir, filepath.FromSlash(archive.executable))
	if isBrowserFile(executable) {
		return executable, "existing_cache", nil
	}
	if !cfg.AutoDownloadChromium {
		return "", "", ErrBrowserNotFound
	}
	if err := installChromium(ctx, cache, dir, archive, seconds(cfg.DownloadConnectionTimeoutSec)); err != nil {
		return "", "", fmt.Errorf("自动下载 Chromium 失败: %w", err)
	}
	return executable, "auto_download", nil
}

func installChromium(ctx context.Context, cache, dir string, archive browserArchive, timeout time.Duration) error {
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(cache, ".chromium-install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	zipPath := filepath.Join(stage, "browser.zip")
	if err := downloadBrowserArchive(ctx, archive.url, zipPath, timeout); err != nil {
		return err
	}
	extracted := filepath.Join(stage, "browser")
	if err := os.Mkdir(extracted, 0o755); err != nil {
		return err
	}
	if err := extractBrowserArchive(ctx, zipPath, extracted); err != nil {
		return err
	}
	executable := filepath.FromSlash(archive.executable)
	if !isBrowserFile(filepath.Join(extracted, executable)) {
		return errors.New("Chromium 下载完成后未检测到可用浏览器文件")
	}
	if err := os.Rename(extracted, dir); err != nil && !isBrowserFile(filepath.Join(dir, executable)) {
		return err
	}
	return nil
}

func downloadBrowserArchive(ctx context.Context, url, destination string, timeout time.Duration) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("浏览器下载返回 HTTP %d", response.StatusCode)
	}
	file, err := os.Create(destination)
	if err != nil {
		return err
	}
	reader := browserDownloadReader{Reader: response.Body, timer: timer, timeout: timeout}
	_, err = io.Copy(file, reader)
	return errors.Join(err, file.Close())
}

type browserDownloadReader struct {
	io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (r browserDownloadReader) Read(data []byte) (int, error) {
	r.timer.Reset(r.timeout)
	return r.Reader.Read(data)
}

func extractBrowserArchive(ctx context.Context, zipPath, destination string) error {
	archive, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer archive.Close()
	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, entry := range archive.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := extractBrowserEntry(root, entry); err != nil {
			return err
		}
	}
	return nil
}

func extractBrowserEntry(root *os.Root, entry *zip.File) error {
	name := filepath.FromSlash(entry.Name)
	if !filepath.IsLocal(name) {
		return fmt.Errorf("无效的 Chromium 归档路径 %q", entry.Name)
	}
	if entry.FileInfo().IsDir() {
		return root.MkdirAll(name, 0o755)
	}
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	in, err := entry.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	if entry.Mode()&os.ModeSymlink != 0 {
		link, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		target := filepath.FromSlash(string(link))
		if filepath.IsAbs(target) || !filepath.IsLocal(filepath.Join(filepath.Dir(name), target)) {
			return fmt.Errorf("无效的 Chromium 归档链接 %q", entry.Name)
		}
		return root.Symlink(target, name)
	}
	if !entry.Mode().IsRegular() {
		return fmt.Errorf("无效的 Chromium 归档文件 %q", entry.Name)
	}
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644|(entry.Mode().Perm()&0o111))
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
