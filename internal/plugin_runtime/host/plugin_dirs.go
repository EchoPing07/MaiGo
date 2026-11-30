package host

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// DefaultBuiltinPluginDir 返回 Python 内置插件目录，对齐 integration._get_builtin_plugin_dirs
func DefaultBuiltinPluginDir(projectRoot string) string {
	projectRoot = strings.TrimSpace(projectRoot)
	if projectRoot == "" {
		return ""
	}
	for _, rel := range []string{
		filepath.Join("plugins", "built_in"),
		filepath.Join("src", "plugins", "built_in"),
	} {
		if candidate := filepath.Join(projectRoot, rel); isDirectory(candidate) {
			return candidate
		}
	}
	return ""
}

// ResolvePluginConfigPath 对齐 src/common/paths.py 的 resolve_plugin_config_path：
// 内置插件只共享代码，配置归实例 config/builtin_plugins；第三方插件配置留在插件目录
func ResolvePluginConfigPath(pluginPath string) string {
	pluginPath = strings.TrimSpace(pluginPath)
	if pluginPath == "" {
		return ""
	}
	builtin := DefaultBuiltinPluginDir(os.Getenv(EnvPluginProjectRoot))
	if builtin != "" {
		if rel, err := filepath.Rel(builtin, pluginPath); err == nil && rel != "." && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if instanceRoot := ResolveInstanceRoot(); instanceRoot != "" {
				return filepath.Join(instanceRoot, "config", "builtin_plugins", rel, "config.toml")
			}
		}
	}
	return filepath.Join(pluginPath, "config.toml")
}

// DefaultThirdPartyPluginDir 返回实例插件目录，对齐 integration._get_third_party_plugin_dirs
func DefaultThirdPartyPluginDir(instanceRoot string) string {
	instanceRoot = strings.TrimSpace(instanceRoot)
	if instanceRoot == "" {
		return ""
	}
	candidate := filepath.Join(instanceRoot, "plugins")
	if isDirectory(candidate) {
		return candidate
	}
	return ""
}

// ResolveInstanceRoot 解析实例根目录：优先 MAIBOT_INSTANCE_DIR，否则当前工作目录
func ResolveInstanceRoot() string {
	if root := strings.TrimSpace(os.Getenv("MAIBOT_INSTANCE_DIR")); root != "" {
		return filepath.Clean(root)
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return ""
}

// ResolvePluginProjectRoot 解析 Python 项目根：优先 MAIBOT_PLUGIN_PROJECT_ROOT，
// 其次当前工作目录及其相邻的 MaiBot / MaiGo 检出目录。
func ResolvePluginProjectRoot() string {
	if value := strings.TrimSpace(os.Getenv(EnvPluginProjectRoot)); value != "" {
		return filepath.Clean(value)
	}
	if cwd, err := os.Getwd(); err == nil {
		for _, rel := range []string{".", "../MaiBot", "../../MaiBot", "../MaiGo", "../../MaiGo", "MaiBot"} {
			candidate := filepath.Clean(filepath.Join(cwd, rel))
			if isPythonProjectRoot(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func isPythonProjectRoot(dir string) bool {
	if dir == "" {
		return false
	}
	markers := []string{
		filepath.Join("plugins", "built_in"),
		filepath.Join("src", "desktop_pet", "pet_window.py"),
		filepath.Join("src", "plugin_runtime", "runner", "runner_main.py"),
	}
	for _, marker := range markers {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

// DefaultPythonBin 返回插件与桌宠子进程使用的 Python 解释器。
// MAIBOT_PLUGIN_PYTHON 优先；项目根存在 .venv 时使用其中的解释器，否则回退 PATH。
func DefaultPythonBin(projectRoot string) string {
	if bin := strings.TrimSpace(os.Getenv(EnvPluginPython)); bin != "" {
		return bin
	}
	projectRoot = strings.TrimSpace(projectRoot)
	if projectRoot != "" {
		var venvPython string
		if runtime.GOOS == "windows" {
			venvPython = filepath.Join(projectRoot, ".venv", "Scripts", "python.exe")
		} else {
			venvPython = filepath.Join(projectRoot, ".venv", "bin", "python")
		}
		if st, err := os.Stat(venvPython); err == nil && !st.IsDir() {
			return venvPython
		}
	}
	if runtime.GOOS == "windows" {
		return "python"
	}
	return "python3"
}

func isDirectory(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}
