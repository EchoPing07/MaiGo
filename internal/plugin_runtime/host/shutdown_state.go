package host

import "sync/atomic"

// 进程级关停状态，对齐 src/common/shutdown.py 的 request_shutdown / is_shutdown_requested
var processShutdownRequested atomic.Bool

// RequestShutdown 标记当前进程已进入关停流程
func RequestShutdown() {
	processShutdownRequested.Store(true)
}

// IsShutdownRequested 返回当前进程是否已进入关停流程
func IsShutdownRequested() bool {
	return processShutdownRequested.Load()
}

// resetShutdownStateForTest 仅测试使用，隔离进程级关停状态
func resetShutdownStateForTest() {
	processShutdownRequested.Store(false)
}
