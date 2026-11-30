package platformio

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestIsLocalOrPrivateHost(t *testing.T) {
	for _, host := range []string{"localhost", "sub.localhost", "127.0.0.1", "::1", "[::1]", "10.0.0.1", "172.16.5.4", "192.168.1.10", "169.254.1.1", "fe80::1", "fc00::1"} {
		if !IsLocalOrPrivateHost(host) {
			t.Fatalf("expected %q to be treated as local/private", host)
		}
	}
	for _, host := range []string{"", "8.8.8.8", "example.com", "cdn.qq.com"} {
		if IsLocalOrPrivateHost(host) {
			t.Fatalf("expected %q not to be treated as local/private", host)
		}
	}
}

func TestSegmentMediaBase64LoopbackBypassProxyAndExceeds64MiB(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	const totalSize = 65<<20 + 512
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/large", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, 1<<20)
		copy(chunk, "\x89PNG\r\n\x1a\n")
		for remaining := totalSize; remaining > 0; {
			n := min(remaining, len(chunk))
			if _, err := w.Write(chunk[:n]); err != nil {
				return
			}
			remaining -= n
		}
	}))
	defer server.Close()

	encoded, err := SegmentMediaBase64(t.Context(), Segment{Kind: SegmentImage, URL: server.URL + "/redirect"})
	if err != nil {
		t.Fatalf("SegmentMediaBase64 failed on >64MiB loopback URL: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode base64 failed: %v", err)
	}
	if len(decoded) != totalSize {
		t.Fatalf("decoded length = %d, want %d", len(decoded), totalSize)
	}
}

func TestSegmentMediaBase64RejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	if _, err := SegmentMediaBase64(t.Context(), Segment{Kind: SegmentFile, URL: dir}); err == nil {
		t.Fatal("expected directory media source to fail")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}
