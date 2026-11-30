package host

// ManifestConflictScanner 重复插件 ID 与 LLM Provider 冲突的扫描端口。
//
// 对齐 MaiBot integration.py:639-663 的冲突扫描：重复 ID 的插件要隔离，
// 同一 client_type 的 LLM Provider 声明冲突也要阻止加载。
// 该逻辑依赖 manifest 校验器（集成层），通过端口注入。
type ManifestConflictScanner interface {
	// ScanManifestConflicts 返回 pluginID -> 阻止原因
	ScanManifestConflicts(pluginDirs []string, hostVersion string, forceCompatibility bool) map[string]string
}
