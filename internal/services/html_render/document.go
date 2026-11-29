package htmlrender

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

//go:embed playwright/injected.js
var injectedScript string

type renderDocument struct {
	target         *chromedp.Target
	world          runtime.ExecutionContextID
	selectorsReady bool
}

func (d *renderDocument) waitForSelector(ctx context.Context, timeout time.Duration, selector string) error {
	return d.waitForElement(ctx, timeout, selector, "Boolean(element)")
}

func (d *renderDocument) waitForVisible(ctx context.Context, timeout time.Duration, selector string) error {
	return d.waitForElement(ctx, timeout, selector, "Boolean(element && engine.elementState(element, 'visible').matches)")
}

func (d *renderDocument) waitForElement(ctx context.Context, timeout time.Duration, selector, expression string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := poll(ctx, func() (bool, error) {
		var ready bool
		err := d.selectElement(ctx, selector, expression, &ready)
		return ready, err
	})
	if err != nil {
		return fmt.Errorf("等待目标元素 %q: %w", selector, err)
	}
	return nil
}

func (d *renderDocument) selectElement(ctx context.Context, selector, expression string, result any) error {
	if !d.selectorsReady {
		const options = `{sdkLanguage:"python", testIdAttributeName:"data-testid",
			stableRafCount:1, browserName:"chromium", isUtilityWorld:true, customEngines:[]}`
		script := "globalThis.renderSelectors = (() => { const module = {};\n" + injectedScript +
			"\nreturn new (module.exports.InjectedScript())(globalThis, " + options + "); })()"
		if err := evaluate(ctx, d.target, d.world, script+"; void 0;", nil); err != nil {
			return err
		}
		d.selectorsReady = true
	}
	quotedSelector, _ := json.Marshal(selector)
	script := `(async () => {
		const engine = globalThis.renderSelectors;
		const parsed = engine.parseSelector(` + string(quotedSelector) + `);
		const element = engine.querySelector(parsed, document, false);
		return ` + expression + `;
	})()`
	return evaluate(ctx, d.target, d.world, script, result)
}

func (d *renderDocument) prepareScreenshot(ctx context.Context) error {
	const prepare = `(async () => {
		const hideCaret = root => {
			for (const element of root.querySelectorAll('*')) {
				if (element.matches('input, textarea, [contenteditable]'))
					element.style.setProperty('caret-color', 'transparent', 'important');
				if (element.shadowRoot)
					hideCaret(element.shadowRoot);
				if (element.localName === 'iframe' && element.contentDocument)
					hideCaret(element.contentDocument);
			}
		};
		hideCaret(document);
		await document.fonts.ready;
	})()`
	return evaluate(ctx, d.target, d.world, prepare, nil)
}

func (d *renderDocument) screenshotRect(ctx context.Context, req Request) (page.Viewport, error) {
	if req.FullPage && req.Selector == "body" {
		const pageSize = `(() => {
			const elements = [document.body, document.documentElement].filter(Boolean);
			const extent = dimension => Math.max(...elements.flatMap(element =>
				['scroll', 'offset', 'client'].map(prefix => element[prefix + dimension])));
			return {width: extent('Width'), height: extent('Height')};
		})()`
		rect := page.Viewport{Scale: 1}
		err := evaluate(ctx, d.target, d.world, pageSize, &rect)
		return rect, err
	}

	const elementRect = `(async () => {
		if (!element || await engine.checkElementStates(element, ['visible', 'stable']))
			return null;
		element.scrollIntoViewIfNeeded();
		const rect = element.getBoundingClientRect();
		if (!rect.width || !rect.height)
			return null;
		return {x: rect.x + scrollX, y: rect.y + scrollY, width: rect.width, height: rect.height};
	})()`
	var rect *page.Viewport
	err := poll(ctx, func() (bool, error) {
		err := d.selectElement(ctx, req.Selector, "await "+elementRect, &rect)
		return rect != nil, err
	})
	if err != nil {
		return page.Viewport{}, fmt.Errorf("截取目标元素 %q: %w", req.Selector, err)
	}
	return enclosingRect(*rect), nil
}
