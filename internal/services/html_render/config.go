package htmlrender

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	maibotcfg "MaiGo/internal/config/maibot"
)

type Config = maibotcfg.PluginRuntimeRenderConfig

func browserPath(instanceDir, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[1:])
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(instanceDir, path)
	}
	return filepath.Clean(path)
}

func seconds(value float64) time.Duration {
	return time.Duration(value * float64(time.Second))
}

func (s *Service) browserCache(cfg Config) string {
	root := strings.TrimSpace(cfg.BrowserInstallRoot)
	if root == "" {
		root = "data/playwright-browsers"
	}
	return browserPath(s.instanceDir, root)
}
