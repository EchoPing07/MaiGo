package snowluma

import (
	"context"
	"testing"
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
