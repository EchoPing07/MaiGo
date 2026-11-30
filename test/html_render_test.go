package test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"MaiGo/internal/config/maibot"
	pluginruntime "MaiGo/internal/plugin_runtime"
	"MaiGo/internal/plugin_runtime/artifact"
	"MaiGo/internal/plugin_runtime/host"
	"MaiGo/internal/plugin_runtime/hostports"
	htmlrender "MaiGo/internal/services/html_render"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

func newHTMLRenderer(t *testing.T) (*htmlrender.Service, *htmlrender.Config) {
	t.Helper()
	cfg, err := maibot.DefaultPluginRuntimeRenderConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.AutoDownloadChromium = false
	if executable := os.Getenv("MAIGO_TEST_RENDER_BROWSER"); executable != "" {
		cfg.ExecutablePath = executable
	}
	service := htmlrender.NewService(t.TempDir(), func() htmlrender.Config { return cfg })
	t.Cleanup(func() { _ = service.Close() })
	return service, &cfg
}

func htmlRenderRequest(html, selector string) htmlrender.Request {
	return htmlrender.Request{
		HTML: html, Selector: selector, ViewportWidth: 120, ViewportHeight: 90,
		DeviceScaleFactor: 2, TimeoutMs: 4000,
	}
}

func renderPNG(t *testing.T, service *htmlrender.Service, request htmlrender.Request) image.Image {
	t.Helper()
	result, err := service.RenderHTMLToPNG(t.Context(), request)
	if errors.Is(err, htmlrender.ErrBrowserNotFound) {
		t.Skip("Chromium is unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString(result.ImageBase64)
	if err != nil {
		t.Fatal(err)
	}
	picture, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if result.MimeType != "image/png" || result.Width != picture.Bounds().Dx() || result.Height != picture.Bounds().Dy() {
		t.Fatalf("unexpected PNG result: %q %dx%d, decoded %v", result.MimeType, result.Width, result.Height, picture.Bounds())
	}
	return picture
}

func TestHTMLRenderNativeBrowser(t *testing.T) {
	service, cfg := newHTMLRenderer(t)
	cfg.RestartAfterRenderCount = 1
	request := htmlRenderRequest(`<!doctype html><main></main><script>
		setTimeout(() => {
			const shadow = document.querySelector('main').attachShadow({mode: 'open'});
			shadow.innerHTML = '<div style="width:40px;height:27px">Card</div>';
		}, 30);
	</script>`, "text=Card")
	request.WaitForSelector = "main >> text=Card"
	request.OmitBackground = true
	picture := renderPNG(t, service, request)
	if picture.Bounds().Size() != image.Pt(80, 54) {
		t.Fatalf("element PNG size = %v", picture.Bounds())
	}
	if _, _, _, alpha := picture.At(79, 53).RGBA(); alpha != 0 {
		t.Fatalf("expected transparent PNG background, alpha = %d", alpha)
	}

	request = htmlRenderRequest(`<!doctype html><body style="margin:0"><div style="height:180px"></div></body>`, "body")
	request.FullPage = true
	picture = renderPNG(t, service, request)
	if picture.Bounds().Size() != image.Pt(240, 360) {
		t.Fatalf("full-page PNG size = %v", picture.Bounds())
	}

	cfg.Enabled = false
	if _, err := service.RenderHTMLToPNG(t.Context(), request); err == nil {
		t.Fatal("disabled renderer accepted a request")
	}
}

func TestHTMLRenderNetworkPolicy(t *testing.T) {
	service, _ := newHTMLRenderer(t)
	var hits atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/javascript")
		_, _ = fmt.Fprint(w, `document.body.style.background = 'red';`)
	}))
	t.Cleanup(source.Close)
	req := htmlRenderRequest(fmt.Sprintf(`<!doctype html><body style="margin:0;background:blue"><script src="%s"></script></body>`, source.URL), "body")
	req.FullPage = true
	req.WaitUntil = "networkidle"
	picture := renderPNG(t, service, req)
	red, _, blue, _ := picture.At(0, 0).RGBA()
	if hits.Load() != 0 || red != 0 || blue != 0xffff {
		t.Fatal("external script ran with allow_network=false")
	}
	req.AllowNetwork = true
	picture = renderPNG(t, service, req)
	red, _, blue, _ = picture.At(0, 0).RGBA()
	if hits.Load() != 1 || red != 0xffff || blue != 0 {
		t.Fatal("external script did not run with allow_network=true")
	}
}

func TestHTMLRenderRemoteBrowser(t *testing.T) {
	executable := os.Getenv("MAIGO_TEST_RENDER_BROWSER")
	if executable == "" {
		t.Skip("MAIGO_TEST_RENDER_BROWSER is required for the remote Chromium fixture")
	}
	profile := t.TempDir()
	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	opts = append(opts, chromedp.ExecPath(executable), chromedp.UserDataDir(profile),
		chromedp.Flag("no-sandbox", true), chromedp.Flag("remote-debugging-port", "0"), remote.WebSocket)
	alloc, stopAlloc := chromedp.NewExecAllocator(t.Context(), opts...)
	defer stopAlloc()
	tab, stopTab := chromedp.NewContext(alloc)
	defer stopTab()
	if err := chromedp.Do(tab); err != nil {
		t.Fatal(err)
	}
	browser := chromedp.FromContext(tab).Browser
	initialPages := browserPageIDs(t, tab, browser)
	activePort, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
	if err != nil {
		t.Fatal(err)
	}
	port, path, ok := strings.Cut(strings.TrimSpace(string(activePort)), "\n")
	if !ok {
		t.Fatalf("invalid DevToolsActivePort: %q", activePort)
	}
	websocketURL := "ws://127.0.0.1:" + strings.TrimSpace(port) + strings.TrimSpace(path)
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/browser/json/version" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": websocketURL})
	}))
	defer discovery.Close()
	service, cfg := newHTMLRenderer(t)
	cfg.BrowserWsEndpoint = discovery.URL + "/browser"
	req := htmlRenderRequest(`<!doctype html><div style="width:10px;height:10px"></div>`, "div")
	if picture := renderPNG(t, service, req); picture.Bounds().Size() != image.Pt(20, 20) {
		t.Fatalf("unexpected remote PNG: %v", picture.Bounds())
	}
	if pages := browserPageIDs(t, tab, browser); len(pages) <= len(initialPages) {
		t.Fatalf("renderer did not attach to the configured browser: %v", pages)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	pages := browserPageIDs(t, tab, browser)
	if len(pages) != len(initialPages) {
		t.Fatalf("external browser has %d pages after disconnect, originally had %d", len(pages), len(initialPages))
	}
	for id := range initialPages {
		if _, ok := pages[id]; !ok {
			t.Fatalf("external page %q did not survive renderer shutdown", id)
		}
	}
}

func browserPageIDs(t *testing.T, ctx context.Context, browser *chromedp.Browser) map[target.ID]struct{} {
	t.Helper()
	targets, err := cdp.Call(ctx, browser, target.GetTargets, target.GetTargetsParams{})
	if err != nil {
		t.Fatal(err)
	}
	pages := make(map[target.ID]struct{})
	for _, info := range targets.TargetInfos {
		if info.Type == "page" {
			pages[info.TargetID] = struct{}{}
		}
	}
	return pages
}

func TestHTMLRenderPluginCapability(t *testing.T) {
	service, _ := newHTMLRenderer(t)
	pluginHost := pluginruntime.NewHost()
	instance := t.TempDir()
	pluginHost.SetInstanceRoot(instance)
	if _, err := host.RegisterHostCapabilities(pluginHost, host.HostCapabilityDeps{Render: hostports.NewRender(service)}); err != nil {
		t.Fatal(err)
	}
	const html = `<!doctype html><div id="card" style="width:30px;height:20px"></div>`
	args := map[string]any{"html": html, "selector": "#card", "device_scale_factor": 2}
	result, err := pluginHost.InvokeCapability(t.Context(), "test.native-render", "render.html2png", args)
	if err != nil {
		t.Fatal(err)
	}
	payload := result.(map[string]any)
	if payload["error"] == htmlrender.ErrBrowserNotFound.Error() {
		t.Skip("Chromium is unavailable")
	}
	checkRenderPayload(t, payload)

	plugins := filepath.Join(instance, "plugins")
	if err := os.Mkdir(plugins, 0o750); err != nil {
		t.Fatal(err)
	}
	writeRenderProbePlugin(t, plugins)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := pluginHost.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	pluginHost.StartGoPlugins(t.Context())
	if pluginHost.LoadedPluginVersions()["test.render-probe"] != "1.0.0" {
		t.Fatalf("native render probe did not load: %v", pluginHost.PluginLoadFailureReasons())
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	response, err := pluginHost.InvokeAPI(ctx, "test.render-probe", "render_probe", map[string]any{"html": html}, 8000)
	if err != nil || response.Error != nil {
		t.Fatalf("native plugin render: %+v, %v", response, err)
	}
	pluginPicture, ok := response.Payload["result"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected native plugin render response: %+v", response.Payload)
	}
	checkRenderedPicture(t, pluginPicture)
}

func checkRenderPayload(t *testing.T, payload map[string]any) {
	t.Helper()
	picture, ok := payload["result"].(map[string]any)
	if payload["success"] != true || !ok {
		t.Fatalf("render capability failed: %v", payload)
	}
	checkRenderedPicture(t, picture)
}

func checkRenderedPicture(t *testing.T, picture map[string]any) {
	t.Helper()
	if picture["mime_type"] != "image/png" || fmt.Sprint(picture["width"]) != "60" || fmt.Sprint(picture["height"]) != "40" {
		t.Fatalf("unexpected capability dimensions: %v x %v (%v)", picture["width"], picture["height"], picture["mime_type"])
	}
}

func writeRenderProbePlugin(t *testing.T, dir string) {
	t.Helper()
	plugin := filepath.Join(dir, "render_probe")
	if err := os.Mkdir(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{
		"manifest_version": 2, "id": "test.render-probe", "name": "Render probe", "version": "1.0.0",
		"description": "Exercises the host rendering capability", "author": {"name": "MaiGo", "url":"https://github.com/Mai-with-u"},
		"license": "MIT", "host_application": {"min_version":"1.4.0","max_version":"1.99.99"},
		"urls": {"repository":"https://github.com/Mai-with-u/MaiBot"},
		"sdk": {"min_version":"2.20.0","max_version":"2.99.99"}, "capabilities":["render.html2png"],
		"i18n": {"default_locale":"zh-CN","supported_locales":["zh-CN"]}
	}`
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module render.probe.fixture\n\ngo 1.26.5\n\nrequire MaiGo v0.0.0\nreplace MaiGo => %q\n", filepath.ToSlash(root))
	for name, content := range map[string]string{"_manifest.json": manifest, "go.mod": goMod, "main.go": renderProbeFixture} {
		if err := os.WriteFile(filepath.Join(plugin, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	executable := artifact.NativeEntrypoint(plugin)
	if err := os.MkdirAll(filepath.Dir(executable), 0o755); err != nil {
		t.Fatal(err)
	}
	runNativePluginCommand(t, plugin, "go", "build", "-o", executable, ".")
}

const renderProbeFixture = `package main

import "MaiGo/plugins/sdk"

func main() {
	err := sdk.Serve(sdk.Plugin{
		Metadata: sdk.Metadata{
			ID: "test.render-probe", Version: "1.0.0",
			Components: []sdk.Component{{
				Type: "API", Name: "render_probe",
				Invoke: func(ctx *sdk.Context, args map[string]any) (any, error) {
					html, _ := args["html"].(string)
					value, err := ctx.Call("render.html2png", map[string]any{
						"html": html, "selector": "#card", "device_scale_factor": 2,
					})
					if err != nil {
						return nil, err
					}
					if payload, ok := value.(map[string]any); ok {
						if result, exists := payload["result"]; exists {
							return result, nil
						}
					}
					return value, nil
				},
			}},
		},
	})
	if err != nil {
		panic(err)
	}
}
`
