package webuiapi

import (
	"errors"
	"net/http"

	"MaiGo/internal/runtime"
)

// handleSystemRestart 对齐 Dashboard POST /api/webui/system/restart。
func (d Deps) handleSystemRestart(w http.ResponseWriter, r *http.Request) {
	if !d.authenticated(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"success": false,
			"message": "未登录",
		})
		return
	}
	d.respondWorkerRestart(w, "麦麦正在重启中...")
}

// respondWorkerRestart 调度 Worker 优雅重启并写出统一响应；调用方负责鉴权。
func (d Deps) respondWorkerRestart(w http.ResponseWriter, successMessage string) {
	if err := runtime.ScheduleWorkerRestart(); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, runtime.ErrRestartRequiresWorker) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": successMessage,
	})
}
