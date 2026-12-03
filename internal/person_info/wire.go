package personinfo

import "MaiGo/internal/llm_models"

// SetFactRouter 注入人物事实 LLM 提取 Router
func (r *Registry) SetFactRouter(router *llm.Router) {
	r.mu.Lock()
	r.factExtractor = nil
	if router != nil {
		r.factExtractor = &FactExtractor{Router: router}
	}
	r.mu.Unlock()
}

// FactExtractorFromRegistry 返回当前 Registry 绑定的提取器
func (r *Registry) FactExtractorFromRegistry() *FactExtractor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.factExtractor
}
