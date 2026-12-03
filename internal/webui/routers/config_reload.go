package webuiapi

import (
	"net/http"
)

func (d Deps) reloadBotConfigOrFail(w http.ResponseWriter) bool {
	if d.ReloadBotConfig == nil {
		return true
	}
	if err := d.ReloadBotConfig(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "配置已写入，但热重载失败"})
		return false
	}
	return true
}

func (d Deps) reloadModelConfigOrFail(w http.ResponseWriter) bool {
	if d.ReloadModelConfig == nil {
		return true
	}
	if err := d.ReloadModelConfig(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"detail": "模型配置已保存，但运行时热重载失败，请检查日志"})
		return false
	}
	return true
}
