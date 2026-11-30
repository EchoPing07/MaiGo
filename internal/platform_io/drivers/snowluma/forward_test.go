package snowluma

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func newTestRouter() *Router {
	return NewRouter(DefaultSettings(), NewRuntimeState(), NewProfileState(OneBotV11Profile), nil, nil)
}

func TestResolveForwardSegmentsNestedInline(t *testing.T) {
	router := newTestRouter()
	message := map[string]any{"raw_message": []any{
		map[string]any{"type": "forward", "data": map[string]any{"messages": []any{
			map[string]any{
				"sender":  map[string]any{"user_id": "1094950020", "nickname": "外层"},
				"content": []any{map[string]any{"type": "text", "data": map[string]any{"text": "外层"}}},
			},
			map[string]any{
				"sender": map[string]any{"user_id": "7", "nickname": "转发者"},
				"content": []any{map[string]any{"type": "forward", "data": map[string]any{"messages": []any{
					map[string]any{
						"sender":  map[string]any{"user_id": "8", "nickname": "内层"},
						"content": []any{map[string]any{"type": "text", "data": map[string]any{"text": "内层"}}},
					},
				}}}},
			},
		}}},
	}}
	router.resolveInboundForwards(context.Background(), message)
	segments := segmentItems(message["raw_message"])
	if len(segments) != 1 || asString(asMap(segments[0])["type"]) != "forward" {
		t.Fatalf("outer forward not resolved: %#v", message["raw_message"])
	}
	nodes := segmentItems(asMap(segments[0])["data"])
	if len(nodes) != 2 {
		t.Fatalf("nodes = %#v", nodes)
	}
	first := asMap(nodes[0])
	if first["user_id"] != nil {
		t.Fatalf("placeholder author was not cleared: %#v", first)
	}
	nested := segmentItems(asMap(nodes[1])["content"])
	if len(nested) != 1 || asString(asMap(nested[0])["type"]) != "forward" {
		t.Fatalf("nested forward was not resolved: %#v", nested)
	}
	inner := segmentItems(asMap(nested[0])["data"])
	if len(inner) != 1 {
		t.Fatalf("inner nodes = %#v", inner)
	}
	text := segmentItems(asMap(inner[0])["content"])
	if len(text) != 1 || segmentTextData(asMap(text[0])["data"]) != "内层" {
		t.Fatalf("inner content = %#v", text)
	}
}

func TestResolveForwardSegmentsDropsEmptyForwardWithoutID(t *testing.T) {
	router := newTestRouter()
	message := map[string]any{"raw_message": []any{
		map[string]any{"type": "forward", "data": map[string]any{}},
	}}
	router.resolveInboundForwards(context.Background(), message)
	if segments := segmentItems(message["raw_message"]); len(segments) != 0 {
		t.Fatalf("empty forward without id must be dropped: %#v", segments)
	}
}

func TestResolveForwardSegmentsPlaceholderWithoutQuery(t *testing.T) {
	router := newTestRouter()
	message := map[string]any{"raw_message": []any{
		map[string]any{"type": "forward", "data": map[string]any{"id": "900"}},
	}}
	router.resolveInboundForwards(context.Background(), message)
	segments := segmentItems(message["raw_message"])
	if len(segments) != 1 || segmentTextData(asMap(segments[0])["data"]) != "[forward]" {
		t.Fatalf("missing remote forward must degrade to placeholder: %#v", segments)
	}
}

func TestResolveForwardSegmentsDeepNestingExceedsFiveLayers(t *testing.T) {
	const totalLayers = 8
	inner := []any{map[string]any{"type": "text", "data": map[string]any{"text": "最深层正文"}}}
	for layer := totalLayers; layer >= 1; layer-- {
		inner = []any{map[string]any{
			"type": "forward",
			"data": map[string]any{
				"messages": []any{
					map[string]any{
						"sender":  map[string]any{"user_id": strconv.Itoa(layer), "nickname": "用户" + strconv.Itoa(layer)},
						"content": inner,
					},
				},
			},
		}}
	}
	message := map[string]any{"raw_message": inner}
	newTestRouter().resolveInboundForwards(context.Background(), message)

	cur := segmentItems(message["raw_message"])
	for layer := 1; layer <= totalLayers; layer++ {
		if len(cur) != 1 || asString(asMap(cur[0])["type"]) != "forward" {
			t.Fatalf("layer %d was truncated: %#v", layer, cur)
		}
		nodes := segmentItems(asMap(cur[0])["data"])
		if len(nodes) != 1 {
			t.Fatalf("layer %d nodes = %#v", layer, nodes)
		}
		cur = segmentItems(asMap(nodes[0])["content"])
	}
	if len(cur) != 1 || segmentTextData(asMap(cur[0])["data"]) != "最深层正文" {
		t.Fatalf("deepest content = %#v", cur)
	}
}

func TestResolveForwardSegmentsSelfReferenceCycleDetection(t *testing.T) {
	t.Run("inline map cycle", func(t *testing.T) {
		cyclicData := map[string]any{}
		cyclicForward := map[string]any{"type": "forward", "data": cyclicData}
		cyclicData["messages"] = []any{
			map[string]any{
				"sender":  map[string]any{"user_id": "10", "nickname": "环节点"},
				"content": []any{map[string]any{"type": "text", "data": map[string]any{"text": "外层正文"}}, cyclicForward},
			},
		}
		message := map[string]any{"raw_message": []any{cyclicForward}}
		newTestRouter().resolveInboundForwards(context.Background(), message)
		segments := segmentItems(message["raw_message"])
		if len(segments) != 1 || asString(asMap(segments[0])["type"]) != "forward" {
			t.Fatalf("outer forward = %#v", segments)
		}
		nodes := segmentItems(asMap(segments[0])["data"])
		if len(nodes) != 1 {
			t.Fatalf("nodes = %#v", nodes)
		}
		content := segmentItems(asMap(nodes[0])["content"])
		if len(content) != 2 || segmentTextData(asMap(content[0])["data"]) != "外层正文" || segmentTextData(asMap(content[1])["data"]) != "[forward]" {
			t.Fatalf("expected cyclic reference degraded to [forward]: %#v", content)
		}
	})

	t.Run("remote forward id cycle and sibling DAG reuse", func(t *testing.T) {
		var queried []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			for {
				var req map[string]any
				if err := wsjson.Read(r.Context(), conn, &req); err != nil {
					return
				}
				if req["action"] != "get_forward_msg" {
					continue
				}
				id := asString(asMap(req["params"])["message_id"])
				queried = append(queried, id)
				var messages []any
				switch id {
				case "1001":
					messages = []any{map[string]any{
						"sender":  map[string]any{"user_id": "1", "nickname": "A"},
						"content": []any{map[string]any{"type": "forward", "data": map[string]any{"id": "1002"}}},
					}}
				case "1002":
					messages = []any{map[string]any{
						"sender": map[string]any{"user_id": "2", "nickname": "B"},
						"content": []any{
							map[string]any{"type": "forward", "data": map[string]any{"id": "1001"}},
							map[string]any{"type": "forward", "data": map[string]any{"id": "1003"}},
						},
					}}
				case "1003":
					messages = []any{map[string]any{
						"sender":  map[string]any{"user_id": "3", "nickname": "Leaf"},
						"content": []any{map[string]any{"type": "text", "data": map[string]any{"text": "叶子节点"}}},
					}}
				}
				_ = wsjson.Write(r.Context(), conn, map[string]any{
					"status": "ok", "retcode": 0, "echo": req["echo"], "data": map[string]any{"messages": messages},
				})
			}
		}))
		defer server.Close()
		opened := make(chan struct{}, 1)
		transport := NewTransport(func(context.Context) error {
			select {
			case opened <- struct{}{}:
			default:
			}
			return nil
		}, nil, nil)
		settings := DefaultSettings()
		settings.Plugin.Enabled = true
		hostPort := strings.TrimPrefix(server.URL, "http://")
		host, portText, _ := strings.Cut(hostPort, ":")
		port, _ := strconv.Atoi(portText)
		settings.Client.Server, settings.Client.Port = host, port
		profile := NewProfileState(OneBotV11Profile)
		transport.Configure(settings.Client, profile)
		if err := transport.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = transport.Stop(context.Background()) }()
		<-opened
		query := NewQueryService(NewActionService(transport, profile))
		router := NewRouter(settings, NewRuntimeState(), profile, query, nil)

		message := map[string]any{"raw_message": []any{
			map[string]any{"type": "forward", "data": map[string]any{"id": "1001"}},
			map[string]any{"type": "forward", "data": map[string]any{"id": "1003"}},
		}}
		router.resolveInboundForwards(t.Context(), message)
		segments := segmentItems(message["raw_message"])
		if len(segments) != 2 || asString(asMap(segments[0])["type"]) != "forward" || asString(asMap(segments[1])["type"]) != "forward" {
			t.Fatalf("expected both top-level forwards resolved: %#v", segments)
		}
		nodesA := segmentItems(asMap(segments[0])["data"])
		nestedB := segmentItems(asMap(nodesA[0])["content"])
		nodesB := segmentItems(asMap(nestedB[0])["data"])
		contentB := segmentItems(asMap(nodesB[0])["content"])
		if len(contentB) != 2 || segmentTextData(asMap(contentB[0])["data"]) != "[forward]" || asString(asMap(contentB[1])["type"]) != "forward" {
			t.Fatalf("unexpected cycle-b resolution: %#v", contentB)
		}
		// 同一消息中的兄弟转发节点可再次展开 leaf（DAG 而非环）
		siblingNodes := segmentItems(asMap(segments[1])["data"])
		siblingContent := segmentItems(asMap(siblingNodes[0])["content"])
		if len(siblingContent) != 1 || segmentTextData(asMap(siblingContent[0])["data"]) != "叶子节点" {
			t.Fatalf("sibling leaf forward failed: %#v", siblingContent)
		}
		if len(queried) != 4 {
			t.Fatalf("expected 4 get_forward_msg calls without infinite recursion, got %v", queried)
		}
	})
}
