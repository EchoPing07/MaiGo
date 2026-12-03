package pluginruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"MaiGo/internal/common/version"
)

// 插件配置监听默认参数，对齐 Python integration.py:1866-1872 的 FileWatcher 配置
const (
	defaultPluginConfigWatchPollInterval = 500 * time.Millisecond
	defaultPluginConfigWatchDebounce     = 600 * time.Millisecond
	// defaultPluginConfigWatchMinInterval 同一插件两次配置回调之间的最小间隔
	defaultPluginConfigWatchMinInterval = time.Second
)

// PluginConfigWatcherOptions 单插件配置文件监听选项
type PluginConfigWatcherOptions struct {
	// PluginDirs 返回当前需要监听的插件根目录
	PluginDirs func() []string
	// OnConfigChanged 某个插件的 config.toml 变化后触发，参数为插件 ID
	OnConfigChanged func(ctx context.Context, pluginID string)
	// PollInterval 轮询间隔
	PollInterval time.Duration
	// Debounce 防抖窗口
	Debounce time.Duration
	// MinInterval 同一插件两次回调之间的最小间隔
	MinInterval time.Duration
}

func (o *PluginConfigWatcherOptions) applyDefaults() {
	if o.PollInterval <= 0 {
		o.PollInterval = defaultPluginConfigWatchPollInterval
	}
	if o.Debounce <= 0 {
		o.Debounce = defaultPluginConfigWatchDebounce
	}
	if o.MinInterval <= 0 {
		o.MinInterval = defaultPluginConfigWatchMinInterval
	}
}

// StartPluginConfigWatcher 轮询每个插件的 config.toml，变化后按插件 ID 定向回调
// 对齐 Python integration.py:1998-2043 的 _refresh_plugin_config_watch_subscriptions
// 与 :2072-2083 的 _handle_plugin_config_changes：配置变更只影响对应插件
func StartPluginConfigWatcher(ctx context.Context, opts PluginConfigWatcherOptions) {
	if opts.PluginDirs == nil || opts.OnConfigChanged == nil {
		return
	}
	opts.applyDefaults()
	validator := NewManifestValidator("")
	validator.HostVersion = version.String()
	validator.SkipPythonPackageDependencies = true
	cache := make(map[string]pluginConfigManifest)
	observed := snapshotPluginConfigs(opts.PluginDirs(), validator, cache)
	go func() {
		pending := map[string]time.Time{}
		lastCallback := map[string]time.Time{}
		ticker := time.NewTicker(opts.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				current := snapshotPluginConfigs(opts.PluginDirs(), validator, cache)
				now := time.Now()
				for pluginID, snap := range current {
					if previous, existed := observed[pluginID]; !existed || !samePluginConfigFile(previous, snap) {
						pending[pluginID] = now.Add(opts.Debounce)
					}
				}
				for pluginID, deadline := range pending {
					if _, exists := current[pluginID]; !exists {
						delete(pending, pluginID)
						continue
					}
					if now.Before(deadline) || now.Sub(lastCallback[pluginID]) < opts.MinInterval {
						continue
					}
					delete(pending, pluginID)
					lastCallback[pluginID] = now
					zap.L().Info("检测到插件配置变更，定向通知该插件", zap.String("plugin_id", pluginID))
					opts.OnConfigChanged(ctx, pluginID)
				}
				// 插件被移除时清理其待处理状态
				for pluginID := range observed {
					if _, exists := current[pluginID]; !exists {
						delete(pending, pluginID)
						delete(lastCallback, pluginID)
					}
				}
				observed = current
			}
		}
	}()
}

type pluginConfigSnapshot struct {
	mod  time.Time
	size int64
}

type pluginConfigManifest struct {
	manifest os.FileInfo
	config   os.FileInfo
	id       string
	seen     bool
}

func samePluginConfigFile(a, b os.FileInfo) bool {
	return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) &&
		a.Mode() == b.Mode() && os.SameFile(a, b)
}

// snapshotPluginConfigs 扫描插件目录下每个插件的 config.toml
func snapshotPluginConfigs(pluginDirs []string, validator *ManifestValidator, cache map[string]pluginConfigManifest) map[string]os.FileInfo {
	snapshot := map[string]os.FileInfo{}
	for path, cached := range cache {
		cached.seen = false
		cache[path] = cached
	}
	for _, rawRoot := range pluginDirs {
		root := strings.TrimSpace(rawRoot)
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || isReservedPluginDependencyDirectory(entry.Name()) {
				continue
			}
			pluginPath := filepath.Join(root, entry.Name())
			configPath := ResolvePluginConfigPath(pluginPath)
			info, err := os.Stat(configPath)
			if err != nil || info.IsDir() {
				continue
			}
			manifest, err := os.Stat(filepath.Join(pluginPath, "_manifest.json"))
			if err != nil || !manifest.Mode().IsRegular() {
				continue
			}
			cached, found := cache[pluginPath]
			if !found || !samePluginConfigFile(cached.manifest, manifest) || !samePluginConfigFile(cached.config, info) {
				pluginID, ok := validator.ReadPluginIDFromPluginPath(pluginPath, false)
				if !ok {
					delete(cache, pluginPath)
					continue
				}
				// Windows 的 FileInfo 延迟读取文件 ID，在缓存前固定当前 ID。
				os.SameFile(manifest, manifest)
				os.SameFile(info, info)
				cached = pluginConfigManifest{manifest: manifest, config: info, id: pluginID}
			} else {
				info = cached.config
			}
			cached.seen = true
			cache[pluginPath] = cached
			snapshot[cached.id] = info
		}
	}
	for path, cached := range cache {
		if !cached.seen {
			delete(cache, path)
		}
	}
	return snapshot
}
