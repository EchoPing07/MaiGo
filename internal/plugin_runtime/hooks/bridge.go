package hooks

import "context"

// RunnerBridge Host 侧插件运行时桥，供 Emit 转发 plugin.invoke_hook
type RunnerBridge interface {
	InvokeHookHandler(ctx context.Context, sub Subscription, hookName string, kwargs map[string]any) (HandlerResult, error)
}
