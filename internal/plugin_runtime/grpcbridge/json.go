package grpcbridge

import (
	"bytes"
	"encoding/json"
)

// encodeJSON 把动态负载编码为 UTF-8 JSON，保持 int64 的十进制原文。
func encodeJSON(value any) ([]byte, error) {
	if value == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(value)
}

// decodeJSONObject 用 UseNumber 解析动态负载，避免 64 位整数被 float64 截断。
func decodeJSONObject(raw []byte) (map[string]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	value = normalizeJSONValue(value)
	if object, ok := value.(map[string]any); ok {
		return object, nil
	}
	return map[string]any{"result": value}, nil
}

func decodeJSONValue(raw []byte) (any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return normalizeJSONValue(value), nil
}

// normalizeJSONValue 把 json.Number 还原为 int64 或 float64，保持整型判定。
func normalizeJSONValue(value any) any {
	switch typed := value.(type) {
	case json.Number:
		if integer, err := typed.Int64(); err == nil {
			return integer
		}
		if decimal, err := typed.Float64(); err == nil {
			return decimal
		}
		return typed.String()
	case map[string]any:
		for key, item := range typed {
			typed[key] = normalizeJSONValue(item)
		}
		return typed
	case []any:
		for index, item := range typed {
			typed[index] = normalizeJSONValue(item)
		}
		return typed
	default:
		return value
	}
}

func textField(object map[string]any, key string) string {
	if value, ok := object[key].(string); ok {
		return value
	}
	return ""
}

func boolField(object map[string]any, key string) bool {
	if value, ok := object[key].(bool); ok {
		return value
	}
	return false
}

func mapField(object map[string]any, key string) map[string]any {
	if value, ok := object[key].(map[string]any); ok {
		return value
	}
	return nil
}

func intField(object map[string]any, key string) int {
	switch value := object[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		if integer, err := value.Int64(); err == nil {
			return int(integer)
		}
	}
	return 0
}

func stringSliceField(object map[string]any, key string) []string {
	items, ok := object[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

func objectSliceField(object map[string]any, key string) []map[string]any {
	items, ok := object[key].([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if entry, ok := item.(map[string]any); ok {
			out = append(out, entry)
		}
	}
	return out
}

func decodeError(raw []byte) map[string]any {
	value, err := decodeJSONValue(raw)
	if err != nil {
		return map[string]any{"details": map[string]any{}, "raw": string(raw)}
	}
	if object, ok := value.(map[string]any); ok {
		return object
	}
	return map[string]any{"details": value}
}
