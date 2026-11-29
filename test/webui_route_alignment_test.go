package test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"MaiGo/internal/host"
	"MaiGo/internal/runtime"
	"MaiGo/internal/services/news"
)

func TestWebUIExtraRoutesAreAbsent(t *testing.T) {
	router := setupTestRouter(newTestDeps(t.TempDir()))
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodPost, "/api/webui/system/request-restart"},
		{http.MethodGet, "/api/webui/system/self-update/status"},
		{http.MethodPost, "/api/webui/system/self-update/check"},
		{http.MethodPost, "/api/webui/system/self-update/check-stream"},
		{http.MethodPost, "/api/webui/system/self-update/apply"},
		{http.MethodGet, "/api/webui/news/status"},
		{http.MethodGet, "/api/webui/html-render/status"},
	} {
		response := serve(router, authenticatedRequest(endpoint.method, endpoint.path, ""))
		if response.Code != http.StatusNotFound {
			t.Errorf("%s %s: got %d, want 404", endpoint.method, endpoint.path, response.Code)
		}
	}
}

func TestWebUIUpstreamRestartAndNews(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[{"id":"1","title":"Dashboard news"}],"total":1}`)
	}))
	defer source.Close()
	deps := newTestDeps(t.TempDir())
	deps.News = news.NewService(news.Config{SourceURL: source.URL, RequestTimeout: time.Second, ItemLimit: 20})
	router := setupTestRouter(deps)
	response := serve(router, authenticatedRequest(http.MethodGet, "/api/webui/news", ""))
	var payload news.Response
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &payload) != nil ||
		len(payload.Items) != 1 || payload.Items[0].Title != "Dashboard news" {
		t.Fatalf("GET news: %d %s", response.Code, response.Body.String())
	}

	t.Setenv(runtime.EnvWorkerProcess, "1")
	restart := make(chan struct{}, 1)
	runtime.SetRestartTrigger(restart)
	t.Cleanup(func() { runtime.SetRestartTrigger(nil) })
	response = serve(router, authenticatedRequest(http.MethodPost, "/api/webui/system/restart", ""))
	if response.Code != http.StatusOK {
		t.Errorf("POST restart: %d %s", response.Code, response.Body.String())
	}
	select {
	case <-restart:
	case <-time.After(3 * time.Second):
		t.Fatal("worker was not notified to restart")
	}
}

func TestWebUIUpstreamHostUpdateRoutes(t *testing.T) {
	t.Setenv("MAIBOT_SOURCE_ROOT", t.TempDir())
	workspace, err := host.OpenWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	webui, err := host.NewWebUI(host.NewSupervisor(workspace), workspace.Config, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	loginURL, err := webui.OpenURL()
	if err != nil {
		t.Fatal(err)
	}
	parsedURL, err := url.Parse(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := url.ParseQuery(parsedURL.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	loginBody, err := json.Marshal(map[string]string{"ticket": fragment.Get("ticket")})
	if err != nil {
		t.Fatal(err)
	}
	handler := webui.Handler()
	login := httptest.NewRequest(http.MethodPost, "/api/host/session", strings.NewReader(string(loginBody)))
	login.Header.Set("X-MaiBot-Host", "1")
	loggedIn := httptest.NewRecorder()
	handler.ServeHTTP(loggedIn, login)
	if loggedIn.Code != http.StatusOK {
		t.Fatalf("host login: %d %s", loggedIn.Code, loggedIn.Body.String())
	}
	cookies := loggedIn.Result().Cookies()
	for _, endpoint := range []struct {
		method, path, body, responseField string
		status                            int
	}{
		{http.MethodGet, "/api/host/maintenance/update", "", "local", http.StatusOK},
		{http.MethodPost, "/api/host/maintenance/update/check", "", "blockers", http.StatusOK},
		{http.MethodPost, "/api/host/maintenance/update", `{}`, "detail", http.StatusUnprocessableEntity},
	} {
		request := httptest.NewRequest(endpoint.method, endpoint.path, strings.NewReader(endpoint.body))
		request.Header.Set("X-MaiBot-Host", "1")
		for _, cookie := range cookies {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var payload map[string]json.RawMessage
		if response.Code != endpoint.status || json.Unmarshal(response.Body.Bytes(), &payload) != nil ||
			len(payload[endpoint.responseField]) == 0 {
			t.Errorf("%s %s: got %d %s", endpoint.method, endpoint.path, response.Code, response.Body.String())
		}
	}
}
