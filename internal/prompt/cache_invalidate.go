package prompt

import "sync"

var (
	invalidateMu sync.Mutex
	invalidate   []func()
)

// RegisterCacheInvalidator 注册 prompt 内存缓存失效回调，对齐 clear_prompt_cache 的全局刷新
func RegisterCacheInvalidator(fn func()) {
	if fn == nil {
		return
	}
	invalidateMu.Lock()
	invalidate = append(invalidate, fn)
	invalidateMu.Unlock()
}

// ClearPromptCache 对齐 prompt_i18n.clear_prompt_cache：立即让运行时模板层重载，不等待目录 mtime 轮询
func ClearPromptCache() {
	invalidateMu.Lock()
	defer invalidateMu.Unlock()
	for _, fn := range invalidate {
		if fn != nil {
			fn()
		}
	}
}
