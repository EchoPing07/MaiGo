package webuiapi

import (
	"net/http"
	"strings"

	"github.com/bytedance/sonic"

	thinkingprobe "MaiGo/internal/webui/services/thinking_probe"
)

// handleModelsProbeThinking 对齐 POST /api/webui/models/probe-thinking
func (d Deps) handleModelsProbeThinking(w http.ResponseWriter, r *http.Request) {
	var request thinkingprobe.Request
	if err := sonic.Unmarshal(readBody(r), &request); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "请求体不是合法 JSON: " + err.Error()})
		return
	}
	request.APIProvider = strings.TrimSpace(request.APIProvider)
	request.ModelIdentifier = strings.TrimSpace(request.ModelIdentifier)
	if request.APIProvider == "" || request.ModelIdentifier == "" {
		writeValidationError(w, "厂商和模型标识不能为空")
		return
	}
	raw, ok := d.modelProviderByName(request.APIProvider)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "未找到 API 提供商，请先保存厂商配置"})
		return
	}
	clientType, _ := raw["client_type"].(string)
	if clientType == "" {
		clientType = "openai"
	}
	if clientType != "openai" && clientType != "openai_responses" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "自动测试仅支持 OpenAI Chat Completions 和 Responses 兼容客户端"})
		return
	}
	provider := catalogAPIProviderFromMap(raw)
	if strings.TrimSpace(provider.BaseUrl) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"detail": "API 提供商缺少基础地址"})
		return
	}
	shouldStop := func() bool {
		return r.Context().Err() != nil
	}
	result := thinkingprobe.Probe(r.Context(), provider, request, shouldStop)
	writeJSON(w, http.StatusOK, result)
}
