package host

import (
	"os"
	"path/filepath"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"MaiGo/internal/platform_io"
	"MaiGo/internal/plugin_runtime/artifact"
	chinesetypo "MaiGo/plugins/built_in/chinese_typo"
)

// PythonBridgePlugin 描述一个由 python_bridge 承接的 Python 插件目录。
type PythonBridgePlugin struct {
	PluginID  string
	PluginDir string
	Config    string
}

// PythonBridgePlugins 扫描插件目录，列出非内置、非 go_native 的 Python 插件。
func (h *Host) PythonBridgePlugins() []PythonBridgePlugin {
	dirs := h.PluginDirs()
	if len(dirs) == 0 {
		for _, dir := range filepath.SplitList(os.Getenv(EnvPluginDirs)) {
			if strings.TrimSpace(dir) != "" {
				dirs = append(dirs, dir)
			}
		}
	}
	blocked := h.BlockedPluginReasons()
	out := make([]PythonBridgePlugin, 0)
	seen := make(map[string]struct{})
	for _, root := range dirs {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			pluginPath := filepath.Join(root, entry.Name())
			if artifact.HasNativeEntrypoint(pluginPath) {
				continue
			}
			if _, err := os.Stat(filepath.Join(pluginPath, "plugin.py")); err != nil {
				continue
			}
			pluginID, ok := readManifestPluginID(pluginPath)
			if !ok {
				continue
			}
			if pluginID == chinesetypo.PluginID || IsNativeAdapter(pluginID) || platformio.DefaultNativeRuntime().IsRegistered(pluginID) {
				continue
			}
			if strings.TrimSpace(blocked[pluginID]) != "" {
				continue
			}
			if _, dup := seen[pluginID]; dup {
				continue
			}
			seen[pluginID] = struct{}{}
			out = append(out, PythonBridgePlugin{
				PluginID:  pluginID,
				PluginDir: pluginPath,
				Config:    ResolvePluginConfigPath(pluginPath),
			})
		}
	}
	return out
}

// IsPythonBridgePlugin 报告指定插件是否由 python_bridge 承接。
func (h *Host) IsPythonBridgePlugin(pluginID string) bool {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return false
	}
	for _, candidate := range h.PythonBridgePlugins() {
		if candidate.PluginID == pluginID {
			return true
		}
	}
	return false
}

// IsEnabledPythonBridgePlugin 判断指定 Python 插件是否在配置中启用。
func (h *Host) IsEnabledPythonBridgePlugin(pluginID string) bool {
	pluginID = strings.TrimSpace(pluginID)
	for _, candidate := range h.PythonBridgePlugins() {
		if candidate.PluginID != pluginID {
			continue
		}
		enabled, err := readCommunityPluginEnabled(candidate.Config)
		return err == nil && enabled
	}
	return false
}

// HasEnabledPythonBridgePlugins 报告是否存在启用中的 Python Bridge 插件。
func (h *Host) HasEnabledPythonBridgePlugins() bool {
	for _, candidate := range h.PythonBridgePlugins() {
		enabled, err := readCommunityPluginEnabled(candidate.Config)
		if err == nil && enabled {
			return true
		}
	}
	return false
}

func readManifestPluginID(pluginPath string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(pluginPath, "_manifest.json"))
	if err != nil {
		return "", false
	}
	text := string(raw)
	const key = `"id"`
	idx := strings.Index(text, key)
	if idx < 0 {
		return "", false
	}
	rest := text[idx+len(key):]
	colon := strings.Index(rest, ":")
	if colon < 0 {
		return "", false
	}
	rest = strings.TrimSpace(rest[colon+1:])
	if !strings.HasPrefix(rest, "\"") {
		return "", false
	}
	rest = rest[1:]
	end := strings.Index(rest, "\"")
	if end < 0 {
		return "", false
	}
	id := strings.TrimSpace(rest[:end])
	return id, id != ""
}

func readCommunityPluginEnabled(configPath string) (bool, error) {
	raw, err := os.ReadFile(filepath.Clean(configPath))
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	var document map[string]any
	if err := toml.Unmarshal(raw, &document); err != nil {
		return false, err
	}
	section, ok := document["plugin"].(map[string]any)
	if !ok {
		return true, nil
	}
	value, ok := section["enabled"]
	if !ok {
		return true, nil
	}
	if typed, ok := value.(bool); ok {
		return typed, nil
	}
	return true, nil
}

// NativePluginConfigRoots 返回已登记原生适配器的配置父目录，供 watcher 扫描
func (h *Host) NativePluginConfigRoots() []string {
	roots := make([]string, 0)
	seen := map[string]struct{}{}
	for _, pluginID := range platformio.DefaultNativeRuntime().ListRegistered() {
		path, err := h.resolveNativePluginConfigPath(pluginID)
		if err != nil || strings.TrimSpace(path) == "" {
			continue
		}
		parent := filepath.Dir(filepath.Dir(path))
		if reg, ok := platformio.DefaultNativeRuntime().Get(pluginID); ok && strings.TrimSpace(reg.ConfigRoot) != "" {
			parent = filepath.Dir(reg.ConfigRoot)
			if parent == "." || parent == "" {
				parent = reg.ConfigRoot
			}
		}
		if _, ok := seen[parent]; ok {
			continue
		}
		seen[parent] = struct{}{}
		roots = append(roots, parent)
	}
	return roots
}
