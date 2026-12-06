package capabilities

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"

	"MaiGo/internal/config"
)

type runtimeSliceCache struct {
	snapshot *config.RuntimeConfig
	data     map[string]any
}

var cachedRuntimeSlice atomic.Pointer[runtimeSliceCache]

// nestedConfigValue 从 map 或 JSON 可序列化对象按点分路径读取配置值
func nestedConfigValue(source any, key string, defaultValue any) any {
	key = strings.TrimSpace(key)
	if key == "" {
		return defaultValue
	}
	root, err := valueAsStringKeyedMap(source)
	if err != nil {
		return defaultValue
	}
	current := any(root)
	for {
		part, rest, hasDot := strings.Cut(key, ".")
		part = strings.TrimSpace(part)
		if part == "" {
			return defaultValue
		}
		node, ok := current.(map[string]any)
		if !ok {
			return defaultValue
		}
		next, ok := node[part]
		if !ok {
			return defaultValue
		}
		current = next
		if !hasDot {
			return current
		}
		key = rest
	}
}

// ValueAsStringKeyedMap 把任意结构转成字符串键的 map
//
// 导出供父包使用：插件配置可能来自 JSON 反序列化的多种形态，
// 统一recover 成 map[string]any 后再按点分路径取值。
func ValueAsStringKeyedMap(source any) (map[string]any, error) {
	return valueAsStringKeyedMap(source)
}

func valueAsStringKeyedMap(source any) (map[string]any, error) {
	if source == nil {
		return map[string]any{}, nil
	}
	if m, ok := source.(map[string]any); ok {
		return m, nil
	}
	b, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// configRuntimeSlice 把当前运行配置序列化为配置根，供 config.get runtime.* 使用
func configRuntimeSlice() map[string]any {
	snapshot := config.Snapshot()
	if snapshot == nil {
		return map[string]any{}
	}
	if cached := cachedRuntimeSlice.Load(); cached != nil && cached.snapshot == snapshot {
		return cached.data
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	cachedRuntimeSlice.Store(&runtimeSliceCache{
		snapshot: snapshot,
		data:     out,
	})
	return out
}

func botConfigSlice(instance BotConfigSource) map[string]any {
	if instance == nil {
		return nil
	}
	return instance.BotConfigSlice()
}

// LookupConfigValue 按点分路径读取配置值（导出给父包使用）
func LookupConfigValue(instance BotConfigSource, key string, defaultValue any) (any, error) {
	return lookupConfigValue(instance, key, defaultValue)
}

func lookupConfigValue(instance BotConfigSource, key string, defaultValue any) (any, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("缺少必要参数 key")
	}
	if strings.HasPrefix(key, "bot.") {
		return nestedConfigValue(botConfigSlice(instance), strings.TrimPrefix(key, "bot."), defaultValue), nil
	}
	if strings.HasPrefix(key, "runtime.") {
		return nestedConfigValue(configRuntimeSlice(), strings.TrimPrefix(key, "runtime."), defaultValue), nil
	}
	runtime := configRuntimeSlice()
	if v := nestedConfigValue(runtime, key, nil); v != nil {
		return v, nil
	}
	bot := botConfigSlice(instance)
	if bot != nil {
		if v := nestedConfigValue(bot, key, nil); v != nil {
			return v, nil
		}
	}
	if defaultValue != nil {
		return defaultValue, nil
	}
	if key == "runtime" {
		return runtime, nil
	}
	if key == "bot" && bot != nil {
		return bot, nil
	}
	return defaultValue, nil
}
