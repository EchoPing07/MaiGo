package test

import (
	"bytes"
	"net/http"
	"net/http/httptest"

	auth "MaiGo/internal/webui/middleware"
	webuiapi "MaiGo/internal/webui/routers"

	"github.com/go-chi/chi/v5"
)

const testSessionToken = "valid-test-token"

func newTestDeps(instanceDir string) webuiapi.Deps {
	authManager := auth.NewManager(func(token string) bool {
		return token == testSessionToken
	})
	return webuiapi.Deps{
		InstanceDir: instanceDir,
		AdminAuth:   authManager,
	}
}

func setupTestRouter(deps webuiapi.Deps) chi.Router {
	router := chi.NewRouter()
	webuiapi.Mount(router, deps)
	return router
}

func authenticatedRequest(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{
		Name:  auth.WebUISessionCookieName,
		Value: testSessionToken,
	})
	return request
}

func serve(router chi.Router, request *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}
