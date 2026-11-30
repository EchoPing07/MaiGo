package snowluma

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestDescribeConnectionErrorHandshakeStatuses(t *testing.T) {
	cases := []struct {
		status int
		token  string
		want   string
	}{
		{http.StatusUnauthorized, "", "未配置 client.token"},
		{http.StatusUnauthorized, "secret", "未通过校验"},
		{http.StatusForbidden, "", "HTTP 403"},
		{http.StatusNotFound, "", "HTTP 404"},
		{http.StatusBadGateway, "", "HTTP 502"},
	}
	for _, tc := range cases {
		got := describeConnectionError(&handshakeError{status: tc.status, err: errors.New("dial")}, tc.token)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("status %d: %q does not contain %q", tc.status, got, tc.want)
		}
	}
}

func TestDescribeConnectionErrorTransportCauses(t *testing.T) {
	if got := describeConnectionError(&net.DNSError{Err: "no such host", Name: "x"}, ""); !strings.Contains(got, "域名解析失败") {
		t.Fatalf("dns error = %q", got)
	}
	if got := describeConnectionError(websocket.CloseError{Code: 1006, Reason: "abnormal"}, ""); !strings.Contains(got, "close_code=1006") {
		t.Fatalf("close error = %q", got)
	}
	if got := describeConnectionError(errors.New("boom"), ""); !strings.Contains(got, "连接或通信异常") {
		t.Fatalf("generic error = %q", got)
	}
}

func TestRedactDialErrorCoversEscapedToken(t *testing.T) {
	token := "a b"
	message := "ws://host/?access_token=" + token + "&again=" + url.QueryEscape(token)
	got := redactDialError(errors.New(message), token)
	if strings.Contains(got, url.QueryEscape(token)) || strings.Contains(got, token) {
		t.Fatalf("token leaked: %q", got)
	}
	if !strings.Contains(got, "access_token=***") {
		t.Fatalf("query token was not redacted: %q", got)
	}
}
