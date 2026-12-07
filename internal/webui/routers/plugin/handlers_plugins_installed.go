package plugin

import (
	"MaiGo/internal/webui/httputil"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pelletier/go-toml/v2"

	maibotcfg "MaiGo/internal/config/maibot"
	"MaiGo/internal/plugin_market"
	pluginruntime "MaiGo/internal/plugin_runtime"
	"MaiGo/internal/plugin_runtime/circuitbreaker"
	chinesetypo "MaiGo/plugins/built_in/chinese_typo"
)

const (
	localPluginMetaCacheMaxEntries    = 256
	localPluginChangelogCacheMaxBytes = 64 * 1024
)

type localPluginMetaCacheEntry struct {
	size     int64
	modTime  int64
	lastUsed uint64
	value    any
}

type localPluginMetaCache struct {
	mu      sync.Mutex
	seq     uint64
	entries map[string]localPluginMetaCacheEntry
}

var installedPluginMetaCache = &localPluginMetaCache{
	entries: make(map[string]localPluginMetaCacheEntry, localPluginMetaCacheMaxEntries),
}

func (c *localPluginMetaCache) get(kind, path string, size, modTime int64) (any, bool) {
	key := kind + "\x00" + path
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || entry.size != size || entry.modTime != modTime {
		return nil, false
	}
	c.seq++
	entry.lastUsed = c.seq
	c.entries[key] = entry
	return entry.value, true
}

func (c *localPluginMetaCache) set(kind, path string, size, modTime int64, value any) {
	key := kind + "\x00" + path
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= localPluginMetaCacheMaxEntries {
		var oldestKey string
		var oldestSeq uint64
		for k, entry := range c.entries {
			if oldestKey == "" || entry.lastUsed < oldestSeq {
				oldestKey = k
				oldestSeq = entry.lastUsed
			}
		}
		if oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.seq++
	c.entries[key] = localPluginMetaCacheEntry{
		size:     size,
		modTime:  modTime,
		lastUsed: c.seq,
		value:    value,
	}
}

func shallowCopyStringAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// handlePluginInstalled 对齐 GET /plugins/installed
func (d Deps) handlePluginInstalled(w http.ResponseWriter, r *http.Request) {
	records := make(map[string]pluginmarketHostRecord)
	if d.PluginHost != nil {
		for _, record := range d.PluginHost.ListPlugins() {
			records[record.PluginID] = pluginmarketHostRecord{
				loaded: true, configError: record.ConfigError, version: record.PluginVersion, goPlugin: record.GoArtifactDigest != "",
			}
		}
	}
	usageAvailable := true
	usage := map[string]float64{}
	var (
		loadStatuses      map[string]string
		loadReasons       map[string]string
		startupLoadStatus string
		startupLoadReason string
		runtimeBadges     map[string][]map[string]any
	)
	if d.PluginHost != nil {
		usageAvailable = d.PluginHost.UsageAvailable()
		if usageAvailable {
			if snapshot := d.PluginHost.UsageSnapshot(); snapshot != nil {
				usage = snapshot
			}
		}
		loadStatuses = d.PluginHost.PluginLoadStatuses()
		loadReasons = d.PluginHost.PluginLoadFailureReasons()
		startupLoadStatus = d.PluginHost.StartupLoadStatus()
		startupLoadReason = d.PluginHost.StartupLoadReason()
		runtimeBadges = d.PluginHost.RuntimeStatusBadgesSnapshot()
	}
	circuits := circuitbreaker.Default().Statuses()
	candidates, err := d.pluginCandidates()
	if err != nil {
		httputil.WriteJSON(w, http.StatusInternalServerError, map[string]any{"detail": "服务器错误: " + err.Error()})
		return
	}
	plugins := make([]map[string]any, 0, len(candidates))
	seen := make(map[string]struct{})
	for _, candidate := range candidates {
		name := candidate.name
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "__") || name == "data" {
			continue
		}
		pluginPath := candidate.path
		manifest, loadErr := candidate.loadManifest()
		if loadErr != nil || manifest == nil {
			continue
		}
		if _, ok := manifest["name"]; !ok {
			continue
		}
		if _, ok := manifest["version"]; !ok {
			continue
		}
		pluginID := strings.TrimSpace(stringFromAny(manifest["id"]))
		if pluginID == "" {
			continue
		}
		if _, duplicate := seen[pluginID]; duplicate {
			continue
		}
		seen[pluginID] = struct{}{}

		enabled := true
		configError := ""
		configPath := d.pluginCandidateConfigPath(candidate, pluginID)
		var enabledValue bool
		var enabledErr error
		if pluginID == chinesetypo.PluginID {
			enabledValue, enabledErr = readBuiltinTypoEnabledFromPath(configPath)
		} else if pluginruntime.IsNativeAdapter(pluginID) {
			enabledValue, enabledErr = readNativePluginEnabled(configPath)
		} else {
			enabledValue, enabledErr = readPluginEnabled(configPath)
		}
		if enabledErr != nil {
			configError = "读取插件 " + pluginID + " 启用配置失败：" + enabledErr.Error()
		} else {
			enabled = enabledValue
		}
		record, registered := records[pluginID]
		if registered && record.goPlugin && record.version != "" {
			manifest["version"] = record.version
		}
		loadStatus := "not_loaded"
		loadError := ""
		if d.PluginHost != nil {
			if status, ok := loadStatuses[pluginID]; ok {
				loadStatus = status
				if status == "failed" || status == "timed_out" {
					loadError = loadReasons[pluginID]
				}
			} else {
				loadStatus = startupLoadStatus
				if loadStatus == "failed" || loadStatus == "timed_out" {
					loadError = startupLoadReason
				}
			}
			// 对齐 Python integration.py:309 的 _plugin_transitions：加载/停止中优先展示过渡状态
			if transition := d.PluginHost.PluginTransition(pluginID); transition != "" {
				loadStatus = transition
			}
		} else if registered {
			loadStatus = "success"
		}
		if record.configError != "" {
			loadStatus = "failed"
			loadError = record.configError
		}
		if configError != "" {
			loadStatus = "failed"
			loadError = configError
		}
		effectiveStatus := loadStatus
		// 配置禁用后运行时状态可能滞后；启停过渡仍展示过渡态，其余一律按禁用展示
		if !enabled && loadStatus != "loading" && loadStatus != "stopping" {
			effectiveStatus = "disabled"
		}
		release, _ := readCachedReleaseReceipt(pluginPath)
		var circuitStatus any
		if status, ok := circuits[pluginID]; ok {
			circuitStatus = status
		}
		plugin := map[string]any{
			"id":             pluginID,
			"manifest":       manifest,
			"builtin":        candidate.builtin,
			"path":           pluginPath,
			"enabled":        enabled,
			"disabled":       !enabled,
			"loaded":         effectiveStatus == "success",
			"load_status":    effectiveStatus,
			"status_badges":  pluginStatusBadges(runtimeBadges, pluginID, effectiveStatus),
			"load_error":     loadErrorOrEmpty(loadError, effectiveStatus),
			"circuit_status": circuitStatus,
			"changelog":      readCandidateChangelog(candidate),
			"release":        release,
		}
		if usageAvailable {
			plugin["usage_seconds"] = usage[pluginID]
		}
		plugins = append(plugins, plugin)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "plugins": plugins, "total": len(plugins)})
}

type pluginmarketHostRecord struct {
	loaded      bool
	configError string
	version     string
	goPlugin    bool
}

func loadErrorOrEmpty(loadError, status string) string {
	if status == "failed" || status == "timed_out" {
		return loadError
	}
	return ""
}

// pluginStatusBadges 只给已加载插件返回运行标记
func pluginStatusBadges(snapshot map[string][]map[string]any, pluginID, status string) []map[string]any {
	if snapshot == nil || status != "success" {
		return []map[string]any{}
	}
	badges := snapshot[pluginID]
	if badges == nil {
		return []map[string]any{}
	}
	return badges
}

// handlePluginUsage 对齐 GET /plugins/usage
func (d Deps) handlePluginUsage(w http.ResponseWriter, r *http.Request) {
	if d.PluginHost != nil && !d.PluginHost.UsageAvailable() {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"usage_seconds": nil})
		return
	}
	usage := map[string]float64{}
	if d.PluginHost != nil {
		if snapshot := d.PluginHost.UsageSnapshot(); snapshot != nil {
			usage = snapshot
		}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"usage_seconds": usage})
}

// handlePluginMarketplaceReviewIdentity 对齐 GET /plugins/marketplace/review-identity
func (d Deps) handlePluginMarketplaceReviewIdentity(w http.ResponseWriter, r *http.Request) {
	username := ""
	if dir := strings.TrimSpace(d.InstanceDir); dir != "" {
		cfg, err := maibotcfg.LoadFromInstanceDir(dir)
		if err != nil {
			httputil.WriteJSON(w, http.StatusInternalServerError, map[string]any{"detail": "服务器错误: " + err.Error()})
			return
		}
		username = strings.TrimSpace(cfg.Bot.Bot.Nickname)
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"username": username})
}

type pluginCandidate struct {
	name     string
	path     string
	builtin  bool
	manifest map[string]any
	bundle   *pluginruntime.BuiltinAdapterBundle
}

func (c pluginCandidate) loadManifest() (map[string]any, error) {
	if c.manifest != nil {
		return shallowCopyStringAnyMap(c.manifest), nil
	}
	manifestPath := filepath.Join(c.path, "_manifest.json")
	info, err := os.Lstat(manifestPath)
	if err != nil {
		if os.IsNotExist(err) && c.bundle != nil {
			return c.bundle.Manifest()
		}
		return pluginmarket.LoadManifestJSON(manifestPath)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return pluginmarket.LoadManifestJSON(manifestPath)
	}
	cleaned := filepath.Clean(manifestPath)
	size := info.Size()
	modTime := info.ModTime().UnixNano()
	if cached, ok := installedPluginMetaCache.get("manifest", cleaned, size, modTime); ok {
		if m, ok := cached.(map[string]any); ok {
			return shallowCopyStringAnyMap(m), nil
		}
	}
	manifest, err := pluginmarket.LoadManifestJSON(manifestPath)
	if err == nil && manifest != nil {
		installedPluginMetaCache.set("manifest", cleaned, size, modTime, manifest)
		return shallowCopyStringAnyMap(manifest), nil
	}
	return manifest, err
}

func readCachedReleaseReceipt(pluginPath string) (map[string]any, error) {
	receiptPath := filepath.Join(pluginPath, ".maibot-release.json")
	info, err := os.Lstat(receiptPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return pluginmarket.ReadReleaseReceipt(pluginPath)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return pluginmarket.ReadReleaseReceipt(pluginPath)
	}
	cleaned := filepath.Clean(receiptPath)
	size := info.Size()
	modTime := info.ModTime().UnixNano()
	if cached, ok := installedPluginMetaCache.get("release", cleaned, size, modTime); ok {
		if receipt, ok := cached.(map[string]any); ok {
			return receipt, nil
		}
	}
	receipt, err := pluginmarket.ReadReleaseReceipt(pluginPath)
	if err == nil && receipt != nil {
		installedPluginMetaCache.set("release", cleaned, size, modTime, receipt)
	}
	return receipt, err
}

func readBuiltinTypoEnabledFromPath(configPath string) (bool, error) {
	cleaned := filepath.Clean(configPath)
	if info, err := os.Stat(cleaned); err == nil && info.Mode().IsRegular() {
		size := info.Size()
		modTime := info.ModTime().UnixNano()
		if cached, ok := installedPluginMetaCache.get("builtin_typo_config", cleaned, size, modTime); ok {
			if enabled, ok := cached.(bool); ok {
				return enabled, nil
			}
		}
		raw, err := readPluginConfigText(configPath)
		if err != nil {
			return false, err
		}
		enabled, err := readBuiltinTypoEnabled(raw)
		if err == nil {
			installedPluginMetaCache.set("builtin_typo_config", cleaned, size, modTime, enabled)
		}
		return enabled, err
	}
	raw, err := readPluginConfigText(configPath)
	if err != nil {
		return false, err
	}
	return readBuiltinTypoEnabled(raw)
}

func (d Deps) pluginCandidateConfigPath(candidate pluginCandidate, id string) string {
	if id == chinesetypo.PluginID {
		return d.builtinTypoConfigPath()
	}
	if bundle, ok := pluginruntime.FindBuiltinAdapterBundle(id); ok {
		return d.nativeAdapterConfigPath(id, bundle.Directory)
	}
	return pluginruntime.ResolvePluginConfigPath(candidate.path)
}

// pluginCandidates 返回第三方与内置插件目录
func (d Deps) pluginCandidates() ([]pluginCandidate, error) {
	root, err := pluginmarket.ResolvePluginsDir(d.InstanceDir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	path := pluginruntime.FindBuiltinPluginPath(chinesetypo.PluginID)
	if path == "" {
		path = filepath.Dir(d.builtinTypoConfigPath())
	}
	candidates := []pluginCandidate{{name: chinesetypo.Directory, path: path, builtin: true, manifest: chinesetypo.Manifest()}}
	for _, entry := range entries {
		if entry.IsDir() {
			candidates = append(candidates, pluginCandidate{name: entry.Name(), path: filepath.Join(root, entry.Name())})
		}
	}
	if builtinRoot := pluginruntime.BuiltinPluginDir(); builtinRoot != "" {
		builtinEntries, err := os.ReadDir(builtinRoot)
		if err != nil {
			return nil, err
		}
		for _, entry := range builtinEntries {
			if entry.IsDir() && entry.Name() != chinesetypo.Directory {
				candidates = append(candidates, pluginCandidate{name: entry.Name(), path: filepath.Join(builtinRoot, entry.Name()), builtin: true})
			}
		}
	}
	for _, bundle := range pluginruntime.BuiltinAdapterBundles() {
		bundleCopy := bundle
		configDir := filepath.Dir(d.nativeAdapterConfigPath(bundle.PluginID, bundle.Directory))
		candidates = append(candidates, pluginCandidate{
			name:    bundle.Directory,
			path:    configDir,
			builtin: true,
			bundle:  &bundleCopy,
		})
	}
	return candidates, nil
}

func readPluginEnabled(configPath string) (bool, error) {
	cleaned := filepath.Clean(configPath)
	info, err := os.Stat(cleaned)
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return true, err
	}
	size := info.Size()
	modTime := info.ModTime().UnixNano()
	if cached, ok := installedPluginMetaCache.get("config", cleaned, size, modTime); ok {
		if enabled, ok := cached.(bool); ok {
			return enabled, nil
		}
	}
	raw, err := os.ReadFile(cleaned)
	if err != nil {
		if os.IsNotExist(err) {
			return true, nil
		}
		return true, err
	}
	var document map[string]any
	if err := toml.Unmarshal(raw, &document); err != nil {
		return true, err
	}
	enabled := true
	if pluginSection, ok := document["plugin"].(map[string]any); ok {
		if value, ok := pluginSection["enabled"]; ok {
			enabled = coerceEnabledValue(value)
		}
	}
	installedPluginMetaCache.set("config", cleaned, size, modTime, enabled)
	return enabled, nil
}

// readNativePluginEnabled 原生适配器门闩：缺文件/缺键=false
func readNativePluginEnabled(configPath string) (bool, error) {
	cleaned := filepath.Clean(configPath)
	info, err := os.Stat(cleaned)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	size := info.Size()
	modTime := info.ModTime().UnixNano()
	if cached, ok := installedPluginMetaCache.get("native_config", cleaned, size, modTime); ok {
		if enabled, ok := cached.(bool); ok {
			return enabled, nil
		}
	}
	raw, err := os.ReadFile(cleaned)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var document map[string]any
	if err := toml.Unmarshal(raw, &document); err != nil {
		return false, err
	}
	enabled := false
	if pluginSection, ok := document["plugin"].(map[string]any); ok {
		if value, ok := pluginSection["enabled"]; ok {
			enabled = coerceEnabledValue(value)
		}
	}
	installedPluginMetaCache.set("native_config", cleaned, size, modTime, enabled)
	return enabled, nil
}

var pluginChangelogFilenames = []string{"CHANGELOG.md", "Changelog.md", "changelog.md", "CHANGELOG.MD"}

func readCandidateChangelog(candidate pluginCandidate) any {
	if text := readLocalPluginChangelog(candidate.path); text != nil {
		return text
	}
	if candidate.bundle != nil {
		if text, ok := candidate.bundle.ReadDocument("changelog"); ok {
			return truncatePluginChangelog(text)
		}
	}
	return nil
}

func truncatePluginChangelog(text string) string {
	if len(text) > 500000 {
		runes := []rune(text)
		if len(runes) > 500000 {
			return string(runes[:500000])
		}
	}
	return text
}

func readLocalPluginChangelog(pluginPath string) any {
	for _, name := range pluginChangelogFilenames {
		fullPath := filepath.Join(pluginPath, name)
		info, err := os.Stat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		cleaned := filepath.Clean(fullPath)
		size := info.Size()
		modTime := info.ModTime().UnixNano()
		if cached, ok := installedPluginMetaCache.get("changelog", cleaned, size, modTime); ok {
			if text, ok := cached.(string); ok {
				return text
			}
		}
		raw, err := os.ReadFile(cleaned)
		if err != nil {
			continue
		}
		text := truncatePluginChangelog(string(raw))
		if len(text) <= localPluginChangelogCacheMaxBytes {
			installedPluginMetaCache.set("changelog", cleaned, size, modTime, text)
		}
		return text
	}
	return nil
}

func stringFromAny(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}
