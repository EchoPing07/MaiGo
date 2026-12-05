package bootstrap

import (
	"context"
	"runtime"
	"runtime/debug"
	"time"
)

func startIdleMemoryRelease(startup *startupLifecycle, pipeline *chatRuntimePipeline) {
	ctx, cancel := context.WithCancel(context.Background())
	startup.AddCleanup("停止空闲内存回收", func(context.Context) error {
		cancel()
		return nil
	})
	const idlePeriod = 10 * time.Minute
	go func() {
		ticker := time.NewTicker(idlePeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				lastInbound := pipeline.lastInbound.Load()
				if now.Sub(time.Unix(0, lastInbound)) < idlePeriod || pipeline.activeInbound.Load() != 0 {
					continue
				}
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)
				if stats.HeapIdle-stats.HeapReleased >= 32<<20 &&
					pipeline.lastInbound.Load() == lastInbound && pipeline.activeInbound.Load() == 0 {
					debug.FreeOSMemory()
				}
			}
		}
	}()
}
