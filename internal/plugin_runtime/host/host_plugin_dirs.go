package host

import (
	"os"
	"path/filepath"
	"strings"
)

// PluginDirs 返回插件扫描根目录，对齐 Python integration._iter_plugin_dirs 的目录来源。
func (h *Host) PluginDirs() []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, 4)
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		out = append(out, dir)
	}
	for _, dir := range filepath.SplitList(os.Getenv(EnvPluginDirs)) {
		add(dir)
	}
	if len(out) == 0 {
		add(DefaultBuiltinPluginDir(ResolvePluginProjectRoot()))
		add(DefaultThirdPartyPluginDir(ResolveInstanceRoot()))
	}
	if len(out) == 0 {
		for _, dir := range []string{filepath.Join("data", "plugins"), "plugins"} {
			if isDirectory(dir) {
				add(dir)
			}
		}
	}
	return out
}
