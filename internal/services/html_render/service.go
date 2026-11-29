package htmlrender

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image/png"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/semaphore"
)

// Service shares a browser across renders and gives each request an isolated browser context.
type Service struct {
	instanceDir string
	config      func() Config
	ctx         context.Context
	cancel      context.CancelFunc
	start       *semaphore.Weighted

	mu          sync.Mutex
	browser     *browserInstance
	renderCount int
	sem         *semaphore.Weighted
	semLimit    int
	active      sync.WaitGroup
	closeOnce   sync.Once
}

func NewService(instanceDir string, config func() Config) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		instanceDir: instanceDir,
		config:      config,
		ctx:         ctx,
		cancel:      cancel,
		start:       semaphore.NewWeighted(1),
	}
}

func (s *Service) RenderHTMLToPNG(ctx context.Context, req Request) (*Result, error) {
	cfg := s.config()
	if !cfg.Enabled {
		return nil, errors.New("插件运行时浏览器渲染能力已禁用")
	}
	req = normalizeRequest(req, cfg)
	if req.HTML == "" {
		return nil, errors.New("缺少必要参数 html")
	}
	s.mu.Lock()
	if err := s.ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.active.Add(1)
	limit := max(1, cfg.ConcurrencyLimit)
	if s.sem == nil || s.semLimit != limit {
		s.sem = semaphore.NewWeighted(int64(limit))
		s.semLimit = limit
	}
	sem := s.sem
	s.mu.Unlock()
	defer s.active.Done()

	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	defer cancel()
	if err := sem.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer sem.Release(1)

	started := time.Now()
	browser, err := s.acquireBrowser(ctx, cfg)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() { s.releaseBrowser(browser, cfg, success) }()
	data, err := capturePNG(ctx, browser, req)
	if err != nil {
		return nil, err
	}
	image, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	success = true
	return &Result{
		ImageBase64: base64.StdEncoding.EncodeToString(data),
		MimeType:    "image/png",
		Width:       image.Width,
		Height:      image.Height,
		RenderMs:    int(time.Since(started).Milliseconds()),
	}, nil
}

func (s *Service) acquireBrowser(ctx context.Context, cfg Config) (*browserInstance, error) {
	if err := s.start.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer s.start.Release(1)

	s.mu.Lock()
	if b := s.browser; b != nil && b.alive() {
		b.users++
		s.mu.Unlock()
		return b, nil
	}
	stale := s.browser
	s.browser = nil
	closeStale := stale != nil && stale.users == 0
	s.mu.Unlock()
	if closeStale {
		stale.close()
	}

	browser, err := s.openBrowser(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if err := errors.Join(ctx.Err(), s.ctx.Err()); err != nil {
		s.mu.Unlock()
		browser.close()
		return nil, err
	}
	browser.users = 1
	s.browser = browser
	s.mu.Unlock()
	return browser, nil
}

func (s *Service) releaseBrowser(browser *browserInstance, cfg Config, success bool) {
	s.mu.Lock()
	if success {
		s.renderCount++
	}
	restart := success && !browser.remote && cfg.RestartAfterRenderCount > 0 &&
		s.renderCount%cfg.RestartAfterRenderCount == 0
	if s.browser == browser && (!success || restart) {
		s.browser = nil
	}
	browser.users--
	closeBrowser := browser != s.browser && browser.users == 0
	s.mu.Unlock()
	if closeBrowser {
		if restart {
			zap.L().Debug("HTML 渲染服务已按累计次数释放本地浏览器")
		}
		browser.close()
	}
}

func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.cancel()
		browser := s.browser
		s.browser = nil
		closeBrowser := browser != nil && browser.users == 0
		s.mu.Unlock()
		if closeBrowser {
			browser.close()
		}
		s.active.Wait()
	})
	return nil
}

func normalizeRequest(req Request, cfg Config) Request {
	req.HTML = strings.TrimSpace(req.HTML)
	req.Selector = strings.TrimSpace(req.Selector)
	if req.Selector == "" {
		req.Selector = "body"
	}
	req.ViewportWidth = max(1, req.ViewportWidth)
	req.ViewportHeight = max(1, req.ViewportHeight)
	req.DeviceScaleFactor = max(1, req.DeviceScaleFactor)
	if req.TimeoutMs <= 0 {
		req.TimeoutMs = max(1, int(cfg.RenderTimeoutSec*1000))
	}
	req.WaitUntil = strings.ToLower(strings.TrimSpace(req.WaitUntil))
	switch req.WaitUntil {
	case "commit", "domcontentloaded", "load", "networkidle":
	default:
		req.WaitUntil = "load"
	}
	req.WaitForSelector = strings.TrimSpace(req.WaitForSelector)
	req.WaitForTimeoutMs = max(0, req.WaitForTimeoutMs)
	return req
}
