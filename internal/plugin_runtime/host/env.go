// Host 与插件运行时环境变量名，对齐 src/plugin_runtime/__init__.py
package host

const (
	EnvPluginDirs               = "MAIBOT_PLUGIN_DIRS"
	EnvForcePluginCompatibility = "MAIBOT_FORCE_PLUGIN_COMPATIBILITY"
	EnvPluginPython             = "MAIBOT_PLUGIN_PYTHON"
	// EnvPluginProjectRoot Python 项目根（含 src/），未设时尝试工作目录及相邻检出
	EnvPluginProjectRoot = "MAIBOT_PLUGIN_PROJECT_ROOT"
)
