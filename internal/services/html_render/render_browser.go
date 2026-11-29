package htmlrender

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

func capturePNG(ctx context.Context, browser *browserInstance, req Request) ([]byte, error) {
	tab, closeTab := chromedp.NewContext(browser.ctx, chromedp.WithNewBrowserContext())
	stop := context.AfterFunc(ctx, closeTab)
	defer closeTab()
	defer stop()
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	initTimer := time.AfterFunc(timeout, closeTab)
	target, err := chromedp.Run(tab, func(_ context.Context, target *chromedp.Target) (*chromedp.Target, error) {
		return target, nil
	})
	if !initTimer.Stop() {
		return nil, fmt.Errorf("创建浏览器页面: %w", context.DeadlineExceeded)
	}
	if err != nil {
		return nil, err
	}
	load, cancelLoad := context.WithTimeout(tab, timeout)
	defer cancelLoad()
	var activity pageActivity
	if err := chromedp.Listen(tab, activity.observe); err != nil {
		return nil, err
	}
	if !req.AllowNetwork {
		if err := blockNetworkRequests(tab, target); err != nil {
			return nil, err
		}
	}
	if err := configurePage(load, target, browser.userAgent, req); err != nil {
		return nil, err
	}
	if _, err := cdp.Call(load, target, page.SetLifecycleEventsEnabled, page.SetLifecycleEventsEnabledParams{Enabled: true}); err != nil {
		return nil, err
	}
	frame, err := cdp.Call(load, target, page.GetFrameTree, cdp.Empty{})
	if err != nil {
		return nil, err
	}
	activity.start(frame.FrameTree.Frame.ID)
	if _, err := cdp.Call(load, target, page.SetDocumentContent, page.SetDocumentContentParams{
		FrameID: frame.FrameTree.Frame.ID, HTML: req.HTML,
	}); err != nil {
		return nil, err
	}
	if req.WaitUntil != "commit" {
		if err := poll(load, func() (bool, error) { return activity.ready(req.WaitUntil), nil }); err != nil {
			return nil, fmt.Errorf("等待页面 %s: %w", req.WaitUntil, err)
		}
	}
	world, err := cdp.Call(load, target, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{
		FrameID: frame.FrameTree.Frame.ID, WorldName: "maibot-html-render",
	})
	if err != nil {
		return nil, err
	}
	cancelLoad()
	document := renderDocument{target: target, world: world.ExecutionContextID}
	if req.WaitForSelector != "" {
		if err := document.waitForSelector(tab, timeout, req.WaitForSelector); err != nil {
			return nil, err
		}
	}
	if req.WaitForTimeoutMs > 0 {
		if err := wait(tab, time.Duration(req.WaitForTimeoutMs)*time.Millisecond); err != nil {
			return nil, err
		}
	}
	return document.capture(tab, timeout, req)
}

func configurePage(ctx context.Context, target *chromedp.Target, userAgent string, req Request) error {
	width, height := int64(req.ViewportWidth), int64(req.ViewportHeight)
	if _, err := cdp.Call(ctx, target, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{
		Width: width, Height: height, DeviceScaleFactor: req.DeviceScaleFactor,
		ScreenWidth: width, ScreenHeight: height,
	}); err != nil {
		return err
	}
	if _, err := cdp.Call(ctx, target, emulation.SetLocaleOverride, emulation.SetLocaleOverrideParams{Locale: "zh-CN"}); err != nil {
		return err
	}
	if _, err := cdp.Call(ctx, target, emulation.SetUserAgentOverride, emulation.SetUserAgentOverrideParams{
		UserAgent: userAgent, AcceptLanguage: "zh-CN",
	}); err != nil {
		return err
	}
	if _, err := cdp.Call(ctx, target, network.Enable, network.EnableParams{}); err != nil {
		return err
	}
	if _, err := cdp.Call(ctx, target, network.SetCacheDisabled, network.SetCacheDisabledParams{CacheDisabled: true}); err != nil {
		return err
	}
	if !req.AllowNetwork {
		_, err := cdp.Call(ctx, target, fetch.Enable, fetch.EnableParams{})
		return err
	}
	return nil
}

func blockNetworkRequests(tab context.Context, target *chromedp.Target) error {
	return chromedp.Listen(tab, func(event any) {
		paused, ok := event.(*fetch.EventRequestPaused)
		if !ok {
			return
		}
		go func() {
			parsed, err := url.Parse(paused.Request.URL)
			if err == nil {
				switch parsed.Scheme {
				case "about", "blob", "data", "file":
					_, _ = cdp.Call(tab, target, fetch.ContinueRequest, fetch.ContinueRequestParams{RequestID: paused.RequestID})
					return
				}
			}
			_, _ = cdp.Call(tab, target, fetch.FailRequest, fetch.FailRequestParams{
				RequestID: paused.RequestID, ErrorReason: network.ErrorReasonBlockedByClient,
			})
		}()
	})
}

type pageActivity struct {
	mu       sync.Mutex
	frame    cdp.FrameID
	domReady bool
	loaded   bool
	pending  map[network.RequestID]struct{}
	lastBusy time.Time
}

func (n *pageActivity) start(frame cdp.FrameID) {
	n.mu.Lock()
	n.frame = frame
	n.pending = make(map[network.RequestID]struct{})
	n.lastBusy = time.Now()
	n.mu.Unlock()
}

func (n *pageActivity) observe(event any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.pending == nil {
		return
	}
	switch event := event.(type) {
	case *page.EventLifecycleEvent:
		if event.FrameID == n.frame {
			switch event.Name {
			case "init":
				n.domReady, n.loaded = false, false
			case "DOMContentLoaded":
				n.domReady = true
			case "load":
				n.loaded = true
			}
		}
	case *network.EventRequestWillBeSent:
		n.pending[event.RequestID] = struct{}{}
	case *network.EventLoadingFinished:
		delete(n.pending, event.RequestID)
		n.lastBusy = time.Now()
	case *network.EventLoadingFailed:
		delete(n.pending, event.RequestID)
		n.lastBusy = time.Now()
	}
}

func (n *pageActivity) ready(state string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	switch state {
	case "domcontentloaded":
		return n.domReady
	case "networkidle":
		return len(n.pending) == 0 && time.Since(n.lastBusy) >= 500*time.Millisecond
	default:
		return n.loaded
	}
}

func (d *renderDocument) capture(ctx context.Context, timeout time.Duration, req Request) ([]byte, error) {
	if !req.FullPage || req.Selector != "body" {
		if err := d.waitForVisible(ctx, timeout, req.Selector); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := d.prepareScreenshot(ctx); err != nil {
		return nil, err
	}
	rect, err := d.screenshotRect(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.OmitBackground {
		if err := setTransparentBackground(ctx, d.target); err != nil {
			return nil, err
		}
	}
	beyondViewport := rect.Width > float64(req.ViewportWidth) || rect.Height > float64(req.ViewportHeight)
	image, err := cdp.Call(ctx, d.target, page.CaptureScreenshot, page.CaptureScreenshotParams{
		Format: page.CaptureScreenshotFormatPng, Clip: &rect, CaptureBeyondViewport: &beyondViewport,
	})
	if err != nil {
		return nil, err
	}
	if len(image.Data) == 0 {
		return nil, errors.New("浏览器截图结果为空")
	}
	return image.Data, nil
}

func setTransparentBackground(ctx context.Context, target *chromedp.Target) error {
	type background struct {
		Color struct {
			R int `json:"r"`
			G int `json:"g"`
			B int `json:"b"`
			A int `json:"a"`
		} `json:"color"`
	}
	// Alpha zero must be sent explicitly because CDP defaults an omitted alpha to 1.
	command := cdp.Command[background, cdp.Empty]{Method: emulation.CommandSetDefaultBackgroundColorOverride}
	_, err := cdp.Call(ctx, target, command, background{})
	return err
}

func evaluate(ctx context.Context, target *chromedp.Target, world runtime.ExecutionContextID, script string, out any) error {
	yes := true
	ret, err := cdp.Call(ctx, target, runtime.Evaluate, runtime.EvaluateParams{
		ContextID: world, Expression: script, AwaitPromise: &yes, ReturnByValue: &yes,
	})
	if err != nil {
		return err
	}
	if exception := ret.ExceptionDetails; exception != nil {
		if exception.Exception != nil && exception.Exception.Description != "" {
			return errors.New(exception.Exception.Description)
		}
		return errors.New(exception.Text)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(ret.Result.Value, out)
}

func poll(ctx context.Context, ready func() (bool, error)) error {
	for {
		done, err := ready()
		if done || err != nil {
			return err
		}
		if err := wait(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
}

func wait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func enclosingRect(rect page.Viewport) page.Viewport {
	const epsilon = 1e-3
	x := math.Floor(rect.X + epsilon)
	y := math.Floor(rect.Y + epsilon)
	return page.Viewport{
		X: x, Y: y, Width: math.Ceil(rect.X+rect.Width-epsilon) - x,
		Height: math.Ceil(rect.Y+rect.Height-epsilon) - y, Scale: 1,
	}
}
