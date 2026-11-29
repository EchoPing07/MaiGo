package runtime

import (
	"errors"
	"os"
	"sync"
	"time"
)

// ErrRestartRequiresWorker 非 Worker 子进程时不能通过退出码 42 请求 Runner 重启。
var ErrRestartRequiresWorker = errors.New("runtime: 仅 Worker 子进程可请求 Runner 重启（需 MAIBOT_RUNTIME_MODE=runner）")

var (
	restartMu      sync.Mutex
	restartTrigger chan struct{}
)

// SetRestartTrigger 注册 Worker 主循环的优雅退出触发器；由 main 在启动 Web 前调用
func SetRestartTrigger(ch chan struct{}) {
	restartMu.Lock()
	restartTrigger = ch
	restartMu.Unlock()
}

// ScheduleWorkerRestart 在短暂延迟后触发 Worker 优雅关闭并以退出码 42 结束。
func ScheduleWorkerRestart() error {
	if !IsWorkerProcess() {
		return ErrRestartRequiresWorker
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		restartMu.Lock()
		ch := restartTrigger
		restartMu.Unlock()
		if ch != nil {
			select {
			case ch <- struct{}{}:
			default:
			}
			return
		}
		// 单进程 Worker（无 Runner）时无法交给外部监督，只能直接退出
		os.Exit(RestartExitCode)
	}()
	return nil
}
