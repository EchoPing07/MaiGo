package test

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"MaiGo/internal/platform_io"
	"MaiGo/internal/platform_io/drivers/snowluma"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/rolandhe/silk-go/pkg/silksdk"
)

func TestSnowlumaStandardWireParity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	wire := make(chan map[string]any, 8)
	adapter, _ := startSnowlumaFixture(t, ctx, "Lagrange", func(_, _ string) bool { return true }, func(action map[string]any) map[string]any {
		wire <- action
		return map[string]any{"message_id": 71}
	}, nil)
	out := platformio.OutboundMessageEnvelope{ChatType: platformio.ChatTypePrivate, TargetID: "123",
		Segments: []platformio.Segment{
			{Kind: platformio.SegmentReply, Text: "qq-notice-synthetic"},
			{Kind: platformio.SegmentDict, Data: map[string]any{"type": "json", "data": `{"app":"example","signature":"preserved"}`}},
		}}
	receipt, err := adapter.Send(ctx, out, platformio.RouteKey{Platform: "qq", AccountID: "42", Scope: "fixture"})
	if err != nil || receipt.ExternalMessageID != "71" {
		t.Fatalf("standard send: %+v, %v", receipt, err)
	}
	action := <-wire
	args := action["params"].(map[string]any)
	parts := args["message"].([]any)
	card := parts[0].(map[string]any)
	if action["action"] != "send_private_msg" || args["user_id"] != float64(123) || len(parts) != 1 ||
		card["type"] != "json" || card["data"].(map[string]any)["data"] != `{"app":"example","signature":"preserved"}` {
		t.Fatalf("unexpected standard request: %#v", action)
	}
	out.Segments = []platformio.Segment{{Kind: platformio.SegmentFile, URL: "https://example.test/file"}}
	if _, err := adapter.Send(ctx, out, platformio.RouteKey{}); err == nil || !strings.Contains(err.Error(), "标准模式") {
		t.Fatalf("standard mode should reject file segments: %v", err)
	}
	if _, err := adapter.CallToolAction(ctx, "send_poke", map[string]any{"user_id": 123}); err == nil || !strings.Contains(err.Error(), "标准模式") {
		t.Fatalf("standard mode should reject vendor actions: %v", err)
	}
	select {
	case action := <-wire:
		t.Fatalf("unexpected vendor action: %#v", action)
	default:
	}
}

func TestSnowlumaForwardAndNoticeWireParity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	inbound := make(chan map[string]any, 2)
	wire := make(chan map[string]any, 16)
	adapter, conn := startSnowlumaFixture(t, ctx, "SnowLuma", func(auth, token string) bool {
		return auth == "Bearer fixture-token" && token == "fixture-token"
	}, func(request map[string]any) map[string]any {
		switch request["action"] {
		case "get_group_info":
			return map[string]any{"group_name": "测试群"}
		case "get_group_member_info":
			return map[string]any{"nickname": "成员"}
		case "get_forward_msg":
			return map[string]any{"messages": []any{map[string]any{
				"sender":  map[string]any{"user_id": 1094950020, "nickname": "转发作者"},
				"message": []any{map[string]any{"type": "text", "data": map[string]any{"text": "转发内容"}}},
			}}}
		case "get_msg":
			wire <- request
			return map[string]any{"message_id": 77, "message_type": "group", "group_id": 123, "message_seq": 9}
		default:
			wire <- request
			return map[string]any{"message_id": 77}
		}
	}, nativeAdapterSink(func(message map[string]any) error {
		inbound <- message
		return nil
	}))
	if err := wsjson.Write(ctx, conn, map[string]any{"post_type": "message", "message_type": "group", "message_id": 70, "user_id": 3,
		"self_id": 42, "group_id": 123, "message": []any{map[string]any{"type": "forward", "data": map[string]any{"id": "forward-fixture"}}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-inbound:
		raw := message["raw_message"].([]any)
		nodes := raw[0].(map[string]any)["data"].([]any)
		node := nodes[0].(map[string]any)
		if message["message_id"] != "70" || node["user_id"] != nil || node["user_nickname"] != "转发作者" {
			t.Fatalf("forwarded placeholder identity: %#v", message)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := wsjson.Write(ctx, conn, map[string]any{"post_type": "notice", "notice_type": "group_recall", "user_id": 3,
		"self_id": 42, "group_id": 123, "message_id": 70}); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-inbound:
		group := message["message_info"].(map[string]any)["group_info"].(map[string]any)
		if message["is_notify"] != true || !strings.Contains(message["processed_plain_text"].(string), "群消息撤回") ||
			!strings.HasPrefix(message["message_id"].(string), "qq-notice-") || group["group_name"] != "测试群" {
			t.Fatalf("notice did not use host message shape: %#v", message)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	out := platformio.OutboundMessageEnvelope{ChatType: platformio.ChatTypeGroup, TargetID: "123",
		Segments: []platformio.Segment{{Kind: platformio.SegmentForward, ForwardNodes: []platformio.ForwardNode{
			{UserID: "3", Nickname: "转发作者", Segments: []platformio.Segment{{Kind: platformio.SegmentText, Text: "转发内容"}}},
		}}}}
	if receipt, err := adapter.Send(ctx, out, platformio.RouteKey{Scope: "fixture"}); err != nil || receipt.ExternalMessageID != "77" {
		t.Fatalf("SnowLuma forward: %+v, %v", receipt, err)
	}
	action, confirmation := <-wire, <-wire
	if action["action"] != "send_group_forward_msg" || action["params"].(map[string]any)["messages"] == nil || confirmation["action"] != "get_msg" {
		t.Fatalf("SnowLuma forward wire: %#v, %#v", action, confirmation)
	}
}

func TestSnowlumaVoiceWireParity(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("FFmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var silk bytes.Buffer
	if err := silksdk.Encode(silksdk.EncodeOptions{
		Input: bytes.NewReader(make([]byte, 4800)), Output: &silk, SampleRate: 24000, Tencent: true,
	}); err != nil {
		t.Fatal(err)
	}
	inbound := make(chan map[string]any, 1)
	_, conn := startSnowlumaFixture(t, ctx, "SnowLuma", func(_, _ string) bool { return true }, func(request map[string]any) map[string]any {
		args := request["params"].(map[string]any)
		if request["action"] != "get_record" || args["file"] != "voice-fixture" || args["out_format"] != "mp3" {
			t.Errorf("unexpected SnowLuma voice action: %#v", request)
		}
		return map[string]any{"base64": base64.StdEncoding.EncodeToString(silk.Bytes())}
	}, nativeAdapterSink(func(message map[string]any) error {
		inbound <- message
		return nil
	}))
	if err := wsjson.Write(ctx, conn, map[string]any{"post_type": "message", "message_type": "private", "message_id": 71, "user_id": 3,
		"self_id": 42, "message": []any{
			map[string]any{"type": "record", "data": map[string]any{"file": "voice-fixture"}},
			map[string]any{"type": "json", "data": map[string]any{"data": `{"app":"com.tencent.miniapp_01","meta":{"detail_1":{"title":"卡片","qqdocurl":"https://example.test/card"}}}`}},
		}}); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-inbound:
		segments := message["raw_message"].([]any)
		voice := segments[0].(map[string]any)
		encoded, _ := voice["binary_data_base64"].(string)
		mp3, err := base64.StdEncoding.DecodeString(encoded)
		if voice["type"] != "voice" || err != nil || len(mp3) < 4 || !bytes.HasPrefix(mp3, []byte("ID3")) {
			t.Fatalf("expected MP3 voice segment, got type=%v bytes=%d", voice["type"], len(mp3))
		}
		info := message["message_info"].(map[string]any)
		config := info["additional_config"].(map[string]any)
		if config["platform_card_payloads"] == nil || !strings.Contains(segments[1].(map[string]any)["data"].(string), "https://example.test/card") {
			t.Fatalf("miniapp metadata or link missing: %#v", message)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func startSnowlumaFixture(t *testing.T, ctx context.Context, app string, auth func(string, string) bool,
	onAction func(map[string]any) map[string]any, inbound snowluma.InboundSink,
) (*snowluma.Adapter, *websocket.Conn) {
	t.Helper()
	ready, socket := make(chan struct{}, 1), make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !auth(r.Header.Get("Authorization"), r.URL.Query().Get("access_token")) {
			t.Error("OneBot handshake omitted configured token")
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		select {
		case socket <- conn:
		case <-ctx.Done():
			return
		}
		for {
			var request map[string]any
			if err := wsjson.Read(ctx, conn, &request); err != nil {
				return
			}
			var data map[string]any
			switch request["action"] {
			case "get_login_info":
				data = map[string]any{"user_id": 42, "nickname": "机器人"}
			case "get_version_info":
				data = map[string]any{"app_name": app}
			default:
				data = onAction(request)
			}
			if err := wsjson.Write(ctx, conn, map[string]any{"status": "ok", "retcode": 0, "echo": request["echo"], "data": data}); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	settings := snowluma.DefaultSettings()
	settings.Plugin.Enabled = true
	settings.Client.Server = host
	settings.Client.Port, err = strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	settings.Client.ConnectionID, settings.Client.Token = "fixture", "fixture-token"
	adapter := snowluma.NewAdapter(settings, &snowluma.HostHooks{Inbound: inbound,
		RegisterDriver: func(context.Context, platformio.Adapter) error {
			ready <- struct{}{}
			return nil
		}})
	if err := adapter.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := adapter.Stop(stop); err != nil {
			t.Error(err)
		}
	})
	select {
	case <-ready:
		return adapter, <-socket
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil, nil
	}
}
