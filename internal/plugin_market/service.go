package pluginmarket

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"MaiGo/internal/plugin_runtime/artifact"
)

const nativeRepoCacheTTL = 10 * time.Second

type nativeRepoCache struct {
	dir       string
	dirMod    int64
	expiresAt time.Time
	repos     map[string]string
}

type catalogPluginKey struct {
	id            string
	marketplaceID string
}

// cachedCatalogSnapshot 不可变目录快照，预计算排序索引、折叠检索串与分类集合
type cachedCatalogSnapshot struct {
	snapshot            *CatalogSnapshot
	availableCategories []string
	compatible          []bool
	nameSortedOrder     []int
	foldedSearchText    []string
	foldedCategories    [][]string
	foldedIDs           []string
	foldedMarketIDs     []string
	foldedNames         []string
	foldedRepoURLs      []string
	indexByKey          map[catalogPluginKey]int
}

// Service 插件市场服务，对齐 plugin_market.service 的只读查询与发布版本解析
type Service struct {
	mu          sync.RWMutex
	instanceDir string
	cache       *MarketCache
	guard       urlGuardOptions
	// enforcePublicOutbound 为动态配置读取器，非空时覆盖 guard 的静态开关
	enforcePublicOutbound func() bool
	// sourcePrefixOverride 仅用于测试：把 Git 源前缀指向本地服务
	sourcePrefixOverride string
	// cloneHook 仅用于测试：替换真实 Git 下载，覆盖安装链的清理与校验分支
	cloneHook       cloneRepositoryHook
	runtime         RuntimeCoordinator
	progress        func(ProgressUpdate)
	gitMaxRetries   int
	feedbackBaseURL string
	operations      *pluginOperationGuard

	nativeReposMu sync.Mutex
	nativeRepos   nativeRepoCache
}

// NewService 创建市场服务，默认启用公网出站校验
func NewService() *Service {
	return &Service{
		cache:           NewMarketCache(256),
		guard:           urlGuardOptions{RequirePublicNetwork: true, AllowFakeIP: true},
		gitMaxRetries:   3,
		feedbackBaseURL: defaultFeedbackBaseURL,
		operations:      newPluginOperationGuard(),
	}
}

// SetInstanceDir 指定实例目录；留空时按 MAIBOT_INSTANCE_DIR 与工作目录解析
func (s *Service) SetInstanceDir(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instanceDir = dir
}

// SetEnforcePublicOutbound 关闭或开启出站公网校验，对齐 webui.enforce_public_outbound_url
func (s *Service) SetEnforcePublicOutbound(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guard.RequirePublicNetwork = enabled
}

// SetEnforcePublicOutboundProvider 注入动态配置读取器，每次请求按当前配置校验
func (s *Service) SetEnforcePublicOutboundProvider(provider func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enforcePublicOutbound = provider
}

// guardForRequest 返回当前请求应使用的出站校验开关
func (s *Service) guardForRequest() urlGuardOptions {
	s.mu.RLock()
	options := s.guard
	provider := s.enforcePublicOutbound
	s.mu.RUnlock()
	if provider != nil {
		options.RequirePublicNetwork = provider()
	}
	return options
}

// SetRuntime 注入插件运行时协调器，用于安装后的加载与重载
func (s *Service) SetRuntime(coordinator RuntimeCoordinator) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtime = coordinator
}

// SetProgressReporter 注入安装进度回调，对齐 update_progress 广播
func (s *Service) SetProgressReporter(reporter func(ProgressUpdate)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress = reporter
}

// setSourcePrefixOverride 仅测试使用：覆盖 Git 源前缀
func (s *Service) setSourcePrefixOverride(prefix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sourcePrefixOverride = prefix
}

func (s *Service) instanceDirectory() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.instanceDir
}

func (s *Service) runtimeCoordinator() RuntimeCoordinator {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.runtime
}

func (s *Service) reportProgress(update ProgressUpdate) {
	s.mu.RLock()
	reporter := s.progress
	s.mu.RUnlock()
	if reporter != nil {
		reporter(update)
	}
}

func buildCachedCatalogSnapshot(snapshot *CatalogSnapshot) *cachedCatalogSnapshot {
	plugins := pluginsFromSnapshot(snapshot)
	count := len(plugins)
	compatible := make([]bool, count)
	nameSortedOrder := make([]int, count)
	foldedSearchText := make([]string, count)
	foldedCategories := make([][]string, count)
	foldedIDs := make([]string, count)
	foldedMarketIDs := make([]string, count)
	foldedNames := make([]string, count)
	foldedRepoURLs := make([]string, count)
	indexByKey := make(map[catalogPluginKey]int, count)

	for i, plugin := range plugins {
		compatible[i] = isCompatible(plugin)
		nameSortedOrder[i] = i
		foldedIDs[i] = strings.ToLower(plugin.ID)
		foldedMarketIDs[i] = strings.ToLower(plugin.MarketplaceID)
		foldedNames[i] = strings.ToLower(plugin.Name)
		foldedRepoURLs[i] = strings.ToLower(plugin.RepositoryURL)
		foldedSearchText[i] = buildFoldedPluginSearchText(plugin)
		if len(plugin.Categories) > 0 {
			cats := make([]string, len(plugin.Categories))
			for j, cat := range plugin.Categories {
				cats[j] = foldSearchText(cat)
			}
			foldedCategories[i] = cats
		}
		key := catalogPluginKey{id: plugin.ID, marketplaceID: plugin.MarketplaceID}
		if _, exists := indexByKey[key]; !exists {
			indexByKey[key] = i
		}
	}

	sort.SliceStable(nameSortedOrder, func(a, b int) bool {
		leftIdx, rightIdx := nameSortedOrder[a], nameSortedOrder[b]
		if foldedNames[leftIdx] != foldedNames[rightIdx] {
			return foldedNames[leftIdx] < foldedNames[rightIdx]
		}
		return plugins[leftIdx].ID < plugins[rightIdx].ID
	})

	return &cachedCatalogSnapshot{
		snapshot:            snapshot,
		availableCategories: collectCategories(plugins),
		compatible:          compatible,
		nameSortedOrder:     nameSortedOrder,
		foldedSearchText:    foldedSearchText,
		foldedCategories:    foldedCategories,
		foldedIDs:           foldedIDs,
		foldedMarketIDs:     foldedMarketIDs,
		foldedNames:         foldedNames,
		foldedRepoURLs:      foldedRepoURLs,
		indexByKey:          indexByKey,
	}
}

func buildFoldedPluginSearchText(plugin PluginCatalogItem) string {
	parts := make([]string, 0, 7+len(plugin.Keywords)+len(plugin.Categories))
	for _, part := range []string{
		plugin.ID,
		plugin.MarketplaceID,
		plugin.Name,
		plugin.Description,
		plugin.RepositoryURL,
		plugin.HomepageURL,
		plugin.Author.Name,
	} {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	for _, part := range plugin.Keywords {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	for _, part := range plugin.Categories {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	return foldSearchText(strings.Join(parts, " "))
}

func (s *Service) catalogSnapshotCacheKey() (string, error) {
	infoSource, err := s.informationSource()
	if err != nil {
		return "", err
	}
	dlSource, err := s.downloadSource()
	if err != nil {
		return "", err
	}
	s.mu.RLock()
	instDir := s.instanceDir
	prefixOverride := s.sourcePrefixOverride
	s.mu.RUnlock()
	return fmt.Sprintf("catalog_snapshot:%s|%s|%s|%s|%s", instDir, infoSource, dlSource.ID, dlSource.RawPrefix, prefixOverride), nil
}

func (s *Service) loadCachedSnapshot(ctx context.Context, forceRefresh bool) (*cachedCatalogSnapshot, map[string]any, error) {
	cacheKey, err := s.catalogSnapshotCacheKey()
	if err != nil {
		return nil, nil, err
	}
	loader := func() (any, error) {
		snapshot, loadErr := s.loadSnapshot(ctx, forceRefresh)
		if loadErr != nil {
			return nil, loadErr
		}
		return buildCachedCatalogSnapshot(snapshot), nil
	}
	raw, info, err := s.cache.GetReadOnly(cacheKey, loader, marketTTL, forceRefresh)
	if err != nil {
		return nil, nil, err
	}
	cached, ok := raw.(*cachedCatalogSnapshot)
	if !ok || cached == nil || cached.snapshot == nil {
		return nil, nil, errMarketCacheResult
	}
	meta := copyAnyMap(cached.snapshot.Meta)
	if info.Hit && meta != nil {
		meta["cache"] = info
	}
	return cached, meta, nil
}

func matchesFoldedCategory(foldedCategories []string, normalizedCategory string) bool {
	if normalizedCategory == "" {
		return true
	}
	for _, item := range foldedCategories {
		if strings.Contains(item, normalizedCategory) {
			return true
		}
	}
	return false
}

func matchesFoldedTerms(searchText string, terms []string) bool {
	for _, term := range terms {
		if !strings.Contains(searchText, term) {
			return false
		}
	}
	return true
}

func filterPluginsCached(plugins []PluginCatalogItem, cached *cachedCatalogSnapshot, query, category string) []PluginCatalogItem {
	terms := foldSearchTerms(query)
	normalizedCategory := foldSearchText(strings.TrimSpace(category))
	if len(terms) == 0 && normalizedCategory == "" {
		out := make([]PluginCatalogItem, len(plugins))
		copy(out, plugins)
		return out
	}
	filtered := make([]PluginCatalogItem, 0, len(plugins))
	for _, plugin := range plugins {
		idx, ok := -1, false
		if cached != nil {
			idx, ok = cached.indexByKey[catalogPluginKey{id: plugin.ID, marketplaceID: plugin.MarketplaceID}]
		}
		if normalizedCategory != "" {
			if ok {
				if !matchesFoldedCategory(cached.foldedCategories[idx], normalizedCategory) {
					continue
				}
			} else {
				matched := false
				for _, item := range plugin.Categories {
					if strings.Contains(foldSearchText(item), normalizedCategory) {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
		}
		if len(terms) > 0 {
			var searchText string
			if ok {
				searchText = cached.foldedSearchText[idx]
			} else {
				searchText = buildFoldedPluginSearchText(plugin)
			}
			if !matchesFoldedTerms(searchText, terms) {
				continue
			}
		}
		filtered = append(filtered, plugin)
	}
	return filtered
}

// List 对齐 get_catalog
func (s *Service) List(ctx context.Context, compatibleOnly bool, forceRefresh bool) (CatalogResponse, error) {
	cached, meta, err := s.loadCachedSnapshot(ctx, forceRefresh)
	if err != nil {
		return CatalogResponse{}, err
	}
	plugins := s.filterForeignNativeReleases(cached.snapshot.Plugins)
	if compatibleOnly {
		plugins = filterCompatible(plugins)
	}
	return CatalogResponse{Success: true, Metadata: meta, Plugins: plugins}, nil
}

func (s *Service) installedNativeRepositories() map[string]string {
	root, err := resolveInstanceRoot(s.instanceDirectory())
	if err != nil {
		return nil
	}
	dir := filepath.Join(root, "plugins")
	dirInfo, err := os.Stat(dir)
	if err != nil || !dirInfo.IsDir() {
		return nil
	}
	cleanedDir := filepath.Clean(dir)
	dirMod := dirInfo.ModTime().UnixNano()
	now := time.Now()

	s.nativeReposMu.Lock()
	if s.nativeRepos.dir == cleanedDir && s.nativeRepos.dirMod == dirMod && now.Before(s.nativeRepos.expiresAt) {
		repos := s.nativeRepos.repos
		s.nativeReposMu.Unlock()
		return repos
	}
	s.nativeReposMu.Unlock()

	entries, err := os.ReadDir(cleanedDir)
	if err != nil {
		return nil
	}
	repositories := make(map[string]string)
	for _, entry := range entries {
		path := filepath.Join(cleanedDir, entry.Name())
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || !artifact.HasNativeEntrypoint(path) {
			continue
		}
		manifest, err := LoadManifestJSON(filepath.Join(path, "_manifest.json"))
		if err == nil {
			if repo := updateSourceURL(manifest); repo != "" {
				repositories[strings.ToLower(strings.TrimSpace(safeString(manifest["id"])))] = repo
			}
		}
	}

	s.nativeReposMu.Lock()
	s.nativeRepos = nativeRepoCache{
		dir:       cleanedDir,
		dirMod:    dirMod,
		expiresAt: time.Now().Add(nativeRepoCacheTTL),
		repos:     repositories,
	}
	s.nativeReposMu.Unlock()
	return repositories
}

func (s *Service) filterForeignNativeReleases(items []PluginCatalogItem) []PluginCatalogItem {
	repositories := s.installedNativeRepositories()
	if len(repositories) == 0 {
		out := make([]PluginCatalogItem, len(items))
		copy(out, items)
		return out
	}
	filtered := make([]PluginCatalogItem, 0, len(items))
	for _, item := range items {
		if repo := repositories[strings.ToLower(item.ID)]; repo == "" || samePluginRepository(repo, item.RepositoryURL) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func samePluginRepository(left, right string) bool {
	normalize := func(value string) string { return strings.TrimSuffix(strings.TrimRight(value, "/"), ".git") }
	return strings.EqualFold(normalize(left), normalize(right))
}

// Search 对齐 search
func (s *Service) Search(ctx context.Context, request SearchRequest) (SearchResponse, error) {
	if err := request.Validate(); err != nil {
		return SearchResponse{}, err
	}
	request.Normalize()
	cached, meta, err := s.loadCachedSnapshot(ctx, request.ForceRefresh)
	if err != nil {
		return SearchResponse{}, err
	}
	plugins := cached.snapshot.Plugins
	var summary map[string]map[string]any
	if request.IncludeStats || request.SortBy != SortName {
		var summaryErr error
		summary, _, _, summaryErr = s.statisticsSnapshot(ctx, request.ForceRefresh)
		if summaryErr != nil {
			return SearchResponse{}, summaryErr
		}
	}

	var filtered []PluginCatalogItem
	if request.SortBy == SortName {
		terms := foldSearchTerms(request.Query)
		normalizedCategory := foldSearchText(strings.TrimSpace(request.Category))
		filtered = make([]PluginCatalogItem, 0, len(plugins))
		for _, idx := range cached.nameSortedOrder {
			if request.CompatibleOnly && !cached.compatible[idx] {
				continue
			}
			if !matchesFoldedCategory(cached.foldedCategories[idx], normalizedCategory) {
				continue
			}
			if len(terms) > 0 && !matchesFoldedTerms(cached.foldedSearchText[idx], terms) {
				continue
			}
			filtered = append(filtered, plugins[idx])
		}
	} else {
		// 统计只按规范化后的 manifest.id 对应；没有记录时保留空值。
		candidates := attachStatistics(plugins, summary)
		if request.CompatibleOnly {
			candidates = filterCompatible(candidates)
		}
		candidates, err = sortStatPlugins(candidates, request.SortBy)
		if err != nil {
			return SearchResponse{}, err
		}
		filtered = filterPluginsCached(candidates, cached, request.Query, request.Category)
	}

	start := (request.Page - 1) * request.Limit
	if start > len(filtered) {
		start = len(filtered)
	}
	end := start + request.Limit
	if end > len(filtered) {
		end = len(filtered)
	}
	pages := 0
	if request.Limit > 0 {
		pages = (len(filtered) + request.Limit - 1) / request.Limit
	}
	drop := []string{"releases"}
	if !request.IncludeManifest {
		drop = append(drop, "manifest")
	}
	if !request.IncludeStats && request.SortBy == SortName {
		drop = append(drop, "stats")
	}
	pageItems := make([]map[string]any, 0, end-start)
	for _, plugin := range filtered[start:end] {
		if request.SortBy == SortName && request.IncludeStats {
			plugin.Stats = summary[plugin.ID]
		}
		pageItems = append(pageItems, pluginToMap(plugin, drop...))
	}
	availableCategories := make([]string, len(cached.availableCategories))
	copy(availableCategories, cached.availableCategories)
	return SearchResponse{
		Success:             true,
		Metadata:            meta,
		Query:               request.Query,
		Category:            request.Category,
		SortBy:              request.SortBy,
		Total:               len(plugins),
		Matched:             len(filtered),
		Page:                request.Page,
		Limit:               request.Limit,
		Pagination:          SearchPagination{TotalPages: pages, HasNext: request.Page < pages, HasPrevious: request.Page > 1 && pages > 0},
		AvailableCategories: availableCategories,
		Plugins:             pageItems,
	}, nil
}

// collectCategories 对齐 sorted({category ...})
func collectCategories(plugins []PluginCatalogItem) []string {
	seen := map[string]struct{}{}
	out := []string{}
	for _, plugin := range plugins {
		for _, category := range plugin.Categories {
			if _, ok := seen[category]; ok {
				continue
			}
			seen[category] = struct{}{}
			out = append(out, category)
		}
	}
	sort.Strings(out)
	return out
}

// FindPlugin 对齐 _resolve：按 ID、名称或仓库地址唯一定位插件
func (s *Service) FindPlugin(ctx context.Context, reference string, forceRefresh bool) (PluginCatalogItem, error) {
	cached, _, err := s.loadCachedSnapshot(ctx, forceRefresh)
	if err != nil {
		return PluginCatalogItem{}, err
	}
	return s.resolvePluginCached(reference, cached)
}

func (s *Service) resolvePlugin(reference string, plugins []PluginCatalogItem) (PluginCatalogItem, error) {
	trimmed := strings.TrimSpace(reference)
	if trimmed == "" {
		return PluginCatalogItem{}, fmt.Errorf("plugin_id 不能为空")
	}
	folded := strings.ToLower(trimmed)
	matches := make([]PluginCatalogItem, 0, 1)
	for _, plugin := range plugins {
		if strings.ToLower(plugin.ID) == folded ||
			strings.ToLower(plugin.MarketplaceID) == folded ||
			strings.ToLower(plugin.Name) == folded ||
			strings.ToLower(plugin.RepositoryURL) == folded {
			matches = append(matches, plugin)
		}
	}
	if len(matches) == 0 {
		matches = filterPlugins(plugins, trimmed, "")
	}
	if len(matches) != 1 {
		candidates := make([]string, 0, 5)
		for _, plugin := range matches {
			if len(candidates) == 5 {
				break
			}
			candidates = append(candidates, plugin.ID)
		}
		status := 404
		if len(matches) > 0 {
			status = 409
		}
		return PluginCatalogItem{}, &MarketError{
			StatusCode: status,
			Message:    "未找到插件或匹配多个插件，请指定准确 ID。候选：" + strings.Join(candidates, ", "),
		}
	}
	return matches[0], nil
}

func (s *Service) resolvePluginCached(reference string, cached *cachedCatalogSnapshot) (PluginCatalogItem, error) {
	trimmed := strings.TrimSpace(reference)
	if trimmed == "" {
		return PluginCatalogItem{}, fmt.Errorf("plugin_id 不能为空")
	}
	plugins := cached.snapshot.Plugins
	folded := strings.ToLower(trimmed)
	matches := make([]PluginCatalogItem, 0, 1)
	for i, plugin := range plugins {
		if cached.foldedIDs[i] == folded ||
			cached.foldedMarketIDs[i] == folded ||
			cached.foldedNames[i] == folded ||
			cached.foldedRepoURLs[i] == folded {
			matches = append(matches, plugin)
		}
	}
	if len(matches) == 0 {
		matches = filterPluginsCached(plugins, cached, trimmed, "")
	}
	if len(matches) != 1 {
		candidates := make([]string, 0, 5)
		for _, plugin := range matches {
			if len(candidates) == 5 {
				break
			}
			candidates = append(candidates, plugin.ID)
		}
		status := 404
		if len(matches) > 0 {
			status = 409
		}
		return PluginCatalogItem{}, &MarketError{
			StatusCode: status,
			Message:    "未找到插件或匹配多个插件，请指定准确 ID。候选：" + strings.Join(candidates, ", "),
		}
	}
	return matches[0], nil
}

// Detail 对齐 get_detail
func (s *Service) Detail(ctx context.Context, pluginID string, forceRefresh bool) (DetailResponse, error) {
	cached, metadata, err := s.loadCachedSnapshot(ctx, forceRefresh)
	if err != nil {
		return DetailResponse{}, err
	}
	plugin, err := s.resolvePluginCached(pluginID, cached)
	if err != nil {
		return DetailResponse{}, err
	}
	source := catalogSource(metadata)
	pluginMap := normalizedCatalogMap(plugin, true)
	index, err := s.loadReleaseIndexWithSource(ctx, source, forceRefresh)
	if err != nil {
		return DetailResponse{}, err
	}
	var entry *PluginReleaseEntry
	for i := range index.Plugins {
		if index.Plugins[i].ID == plugin.MarketplaceID {
			entry = &index.Plugins[i]
			break
		}
	}
	if entry == nil {
		return DetailResponse{}, fmt.Errorf("版本索引中没有插件 %s", plugin.MarketplaceID)
	}
	releases := releaseDescription(entry, plugin.Manifest)
	return DetailResponse{Success: true, Metadata: metadata, Plugin: pluginMap, Releases: releases}, nil
}

// Stats 对齐 get_stats：读取独立缓存的官方统计
func (s *Service) Stats(ctx context.Context, pluginID string, forceRefresh bool) (StatsResponse, error) {
	stats, info, targetURL, err := s.statisticsPlugin(ctx, pluginID, forceRefresh)
	if err != nil {
		return StatsResponse{}, err
	}
	return StatsResponse{
		Success: true,
		Metadata: map[string]any{
			"source": "official", "source_url": targetURL, "cache": info,
		},
		Stats: stats,
	}, nil
}

// LoadReleaseIndex 对齐 load_release_index
func (s *Service) LoadReleaseIndex(ctx context.Context, forceRefresh bool) (*PluginReleaseIndex, error) {
	source, err := s.informationSource()
	if err != nil {
		return nil, err
	}
	return s.loadReleaseIndexWithSource(ctx, source, forceRefresh)
}

// LoadPluginReleaseEntry 对齐 load_plugin_release_entry
func (s *Service) LoadPluginReleaseEntry(ctx context.Context, pluginID string, forceRefresh bool) (*PluginReleaseEntry, error) {
	source, err := s.informationSource()
	if err != nil {
		return nil, err
	}
	index, err := s.loadReleaseIndexWithSource(ctx, source, forceRefresh)
	if err != nil {
		return nil, err
	}
	folded := strings.ToLower(pluginID)
	for i := range index.Plugins {
		entry := &index.Plugins[i]
		if strings.ToLower(entry.ID) == folded {
			return entry, nil
		}
		if entry.ManifestID != nil && strings.ToLower(*entry.ManifestID) == folded {
			return entry, nil
		}
	}
	return nil, nil
}

// ResolveRelease 对齐 service.resolve_release：安装前强制刷新远端发布状态
func (s *Service) ResolveRelease(ctx context.Context, pluginID, version string) (*PluginReleaseEntry, *PluginRelease, error) {
	entry, err := s.LoadPluginReleaseEntry(ctx, pluginID, true)
	if err != nil {
		return nil, nil, err
	}
	if entry == nil {
		return nil, nil, &MarketError{StatusCode: 404, Message: "插件尚未收录到版本索引，请先同步插件中心"}
	}
	if entry.SyncError != nil {
		return nil, nil, &MarketError{StatusCode: 409, Message: "插件版本同步失败：" + *entry.SyncError}
	}
	if entry.Mode == "branch" {
		if version != "latest" {
			return nil, nil, &MarketError{StatusCode: 400, Message: "该插件尚未发布 Release，只支持分支安装"}
		}
		return entry, nil, nil
	}
	if len(entry.Versions) == 0 {
		return nil, nil, &MarketError{StatusCode: 400, Message: "暂无可安装版本"}
	}
	description := describeEntry(entry)
	target := version
	if version == "latest" {
		if description.RecommendedVersion == nil {
			return nil, nil, &MarketError{StatusCode: 400, Message: "没有可安装的兼容稳定版本"}
		}
		target = *description.RecommendedVersion
	}
	release := findReleaseVersion(entry, target)
	if release == nil {
		message := "发布版本不存在"
		if version == "latest" {
			message = "没有可安装的兼容稳定版本"
		}
		return nil, nil, &MarketError{StatusCode: 400, Message: message}
	}
	if reasons := releaseCompatibility(*release); len(reasons) > 0 {
		return nil, nil, &MarketError{StatusCode: 400, Message: strings.Join(reasons, "；")}
	}
	return entry, release, nil
}

// normalizedCatalogMap 输出 dashboard 口径的插件字典，可选是否带 manifest
func normalizedCatalogMap(plugin PluginCatalogItem, includeManifest bool) map[string]any {
	dependencies := plugin.Dependencies
	if dependencies == nil {
		dependencies = []any{}
	}
	out := map[string]any{
		"id":                plugin.ID,
		"marketplace_id":    plugin.MarketplaceID,
		"manifest_version":  plugin.ManifestVersion,
		"name":              plugin.Name,
		"version":           plugin.Version,
		"description":       plugin.Description,
		"author":            plugin.Author,
		"license":           plugin.License,
		"host_application":  plugin.HostApplication,
		"sdk":               plugin.SDK,
		"repository_url":    plugin.RepositoryURL,
		"homepage_url":      plugin.HomepageURL,
		"documentation_url": plugin.DocumentationURL,
		"issues_url":        plugin.IssuesURL,
		"keywords":          plugin.Keywords,
		"categories":        plugin.Categories,
		"capabilities":      plugin.Capabilities,
		"dependencies":      dependencies,
		"default_locale":    plugin.DefaultLocale,
		"locales_path":      plugin.LocalesPath,
		"source":            plugin.Source,
		"stats":             plugin.Stats,
	}
	if includeManifest {
		out["manifest"] = plugin.Manifest
	}
	return out
}

// pluginToMap 把插件条目转成字典并删除指定字段，对齐 Python 的字典裁剪
func pluginToMap(plugin PluginCatalogItem, dropFields ...string) map[string]any {
	out := normalizedCatalogMap(plugin, plugin.Manifest != nil)
	dropped := map[string]struct{}{}
	for _, field := range dropFields {
		dropped[field] = struct{}{}
	}
	if _, ok := dropped["manifest"]; ok {
		delete(out, "manifest")
	}
	if _, ok := dropped["stats"]; ok {
		delete(out, "stats")
	} else if plugin.Stats == nil {
		out["stats"] = nil
	} else {
		out["stats"] = plugin.Stats
	}
	if _, ok := dropped["releases"]; !ok {
		out["releases"] = plugin.Releases
	}
	if _, ok := dropped["assets"]; !ok {
		if plugin.Assets == nil {
			out["assets"] = nil
		} else {
			out["assets"] = plugin.Assets
		}
	}
	if _, ok := dropped["changelog"]; !ok {
		out["changelog"] = plugin.Changelog
	}
	if _, ok := dropped["published_at"]; !ok {
		out["published_at"] = plugin.PublishedAt
	}
	if _, ok := dropped["updated_at"]; !ok {
		out["updated_at"] = plugin.UpdatedAt
	}
	return out
}

// setFeedbackBaseURL 仅测试使用：覆盖评论服务地址
func (s *Service) setFeedbackBaseURL(baseURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.feedbackBaseURL = baseURL
}
