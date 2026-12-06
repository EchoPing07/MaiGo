package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"MaiGo/internal/plugin_runtime/artifact"
	"MaiGo/internal/plugin_runtime/protocol"
	chinesetypo "MaiGo/plugins/built_in/chinese_typo"
)

const (
	goPluginOperationTimeout  = 30 * time.Second
	goPluginSourceIndexTTL    = 5 * time.Second
	goPluginStartConcurrency  = 4
)

type goPluginSourceEntry struct {
	dir    string
	mode   artifact.Mode
	hidden bool
}

type goPluginDirStamp struct {
	path    string
	exists  bool
	modTime time.Time
}

type goPluginSourceIndex struct {
	dirs    []goPluginDirStamp
	builtAt time.Time
	entries map[string]goPluginSourceEntry
}

type goPluginRuntime struct {
	mu          sync.RWMutex
	active      map[string]*goPlugin
	operations  sync.Map
	validate    func(string, map[string]string, bool) error
	sourceIndex *goPluginSourceIndex
}

type goPlugin struct {
	process    *artifact.Process
	prepared   artifact.Prepared
	record     PluginRecord
	comps      []protocol.ComponentDeclaration
	webui      map[string]any
	config     map[string]any
	dataDir    string
	runtimeDir string
	calls      atomic.Bool

	mu      sync.Mutex
	active  bool
	users   int
	drained chan struct{}
}

func (p *goPlugin) lease() (func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active || p.drained != nil {
		return nil, fmt.Errorf("插件 %s 未就绪", p.prepared.ID)
	}
	p.users++
	return func() {
		p.mu.Lock()
		p.users--
		if p.users == 0 && p.drained != nil {
			close(p.drained)
		}
		p.mu.Unlock()
	}, nil
}

func (p *goPlugin) drain(ctx context.Context) error {
	p.mu.Lock()
	done := make(chan struct{})
	p.drained = done
	if p.users == 0 {
		close(done)
	}
	p.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		p.resume()
		return ctx.Err()
	}
}

func (p *goPlugin) resume() {
	p.mu.Lock()
	p.drained = nil
	p.active = true
	p.mu.Unlock()
}

// SetGoPluginValidator supplies package and dependency validation without coupling Host to the installer.
func (h *Host) SetGoPluginValidator(validate func(string, map[string]string, bool) error) {
	h.goPlugins.mu.Lock()
	h.goPlugins.validate = validate
	h.goPlugins.mu.Unlock()
}

func (h *Host) goPluginInstance(id string) *goPlugin {
	h.goPlugins.mu.RLock()
	defer h.goPlugins.mu.RUnlock()
	return h.goPlugins.active[id]
}

func (h *Host) setGoPlugin(id string, plugin *goPlugin) {
	h.goPlugins.mu.Lock()
	defer h.goPlugins.mu.Unlock()
	if plugin == nil {
		delete(h.goPlugins.active, id)
		return
	}
	if h.goPlugins.active == nil {
		h.goPlugins.active = make(map[string]*goPlugin)
	}
	h.goPlugins.active[id] = plugin
}

func (h *Host) goPluginRoot() string {
	h.mu.RLock()
	root := h.instanceRoot
	h.mu.RUnlock()
	if root == "" {
		root = ResolveInstanceRoot()
	}
	return root
}

// InstalledPluginDirs 返回实例插件目录与 Host.PluginDirs 的合集。
func (h *Host) InstalledPluginDirs() []string {
	dirs := h.PluginDirs()
	instance := filepath.Join(h.goPluginRoot(), "plugins")
	if slices.Contains(dirs, instance) {
		return dirs
	}
	return append([]string{instance}, dirs...)
}

func (h *Host) invalidateGoPluginSourceIndex() {
	h.goPlugins.mu.Lock()
	h.goPlugins.sourceIndex = nil
	h.goPlugins.mu.Unlock()
}

func dirStampsEqual(a, b []goPluginDirStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].path != b[i].path || a[i].exists != b[i].exists || !a[i].modTime.Equal(b[i].modTime) {
			return false
		}
	}
	return true
}

func scanInstalledPluginSources(dirs []string) map[string]goPluginSourceEntry {
	entries := make(map[string]goPluginSourceEntry)
	for _, dir := range dirs {
		dirEntries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range dirEntries {
			if !entry.IsDir() {
				continue
			}
			candidate := filepath.Join(dir, entry.Name())
			raw, err := os.ReadFile(filepath.Join(candidate, "_manifest.json"))
			if err != nil {
				continue
			}
			var manifest struct {
				ID       string `json:"id"`
				PluginID string `json:"plugin_id"`
			}
			if json.Unmarshal(raw, &manifest) != nil {
				continue
			}
			id := strings.TrimSpace(firstNonEmpty(manifest.ID, manifest.PluginID))
			if id == "" || id == chinesetypo.PluginID || IsNativeAdapter(id) {
				continue
			}
			mode := artifact.PackageMode(candidate)
			hidden := strings.HasPrefix(entry.Name(), ".")
			if existing, ok := entries[id]; ok {
				if existing.mode == artifact.ModeNative {
					continue
				}
				if mode != artifact.ModeNative {
					continue
				}
			}
			entries[id] = goPluginSourceEntry{dir: candidate, mode: mode, hidden: hidden}
		}
	}
	return entries
}

func (h *Host) goPluginSourceIndexSnapshot() map[string]goPluginSourceEntry {
	dirs := h.InstalledPluginDirs()
	stamps := make([]goPluginDirStamp, len(dirs))
	for i, dir := range dirs {
		stamps[i].path = dir
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			stamps[i].exists = true
			stamps[i].modTime = info.ModTime()
		}
	}

	h.goPlugins.mu.RLock()
	cached := h.goPlugins.sourceIndex
	if cached != nil && time.Since(cached.builtAt) < goPluginSourceIndexTTL && dirStampsEqual(cached.dirs, stamps) {
		entries := cached.entries
		h.goPlugins.mu.RUnlock()
		return entries
	}
	h.goPlugins.mu.RUnlock()

	entries := scanInstalledPluginSources(dirs)
	h.goPlugins.mu.Lock()
	h.goPlugins.sourceIndex = &goPluginSourceIndex{
		dirs:    stamps,
		builtAt: time.Now(),
		entries: entries,
	}
	h.goPlugins.mu.Unlock()
	return entries
}

func (h *Host) goPluginSource(id string) string {
	if id == chinesetypo.PluginID || IsNativeAdapter(id) {
		return ""
	}
	entries := h.goPluginSourceIndexSnapshot()
	entry, ok := entries[id]
	if !ok || entry.mode != artifact.ModeNative {
		return ""
	}
	return entry.dir
}

// ManagesGoPlugin reports whether a plugin is installed or active in the Go runtime.
func (h *Host) ManagesGoPlugin(id string) bool {
	return h.goPluginInstance(id) != nil || h.goPluginSource(id) != ""
}

func (h *Host) goPluginIDs() []string {
	entries := h.goPluginSourceIndexSnapshot()
	out := make([]string, 0, len(entries))
	for id, entry := range entries {
		if entry.mode == artifact.ModeNative && !entry.hidden {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// StartGoPlugins loads installed executable plugins via the same path used by WebUI.
func (h *Host) StartGoPlugins(ctx context.Context) {
	if _, err := h.ensureUsageTracking(); err != nil {
		zap.L().Warn("启动插件使用时长记录失败", zap.Error(err))
	}
	h.invalidateGoPluginSourceIndex()
	remaining := h.goPluginIDs()
	type startOutcome struct {
		status string
		err    error
	}
	for len(remaining) > 0 {
		if err := ctx.Err(); err != nil {
			return
		}
		outcomes := make([]startOutcome, len(remaining))
		if len(remaining) == 1 {
			outcomes[0].status, outcomes[0].err = h.applyGoPlugin(ctx, remaining[0], false)
		} else {
			workers := min(len(remaining), goPluginStartConcurrency)
			sem := make(chan struct{}, workers)
			var wg sync.WaitGroup
			for i, id := range remaining {
				if err := ctx.Err(); err != nil {
					break
				}
				sem <- struct{}{}
				wg.Add(1)
				go func(idx int, pluginID string) {
					defer wg.Done()
					defer func() { <-sem }()
					if ctx.Err() != nil {
						return
					}
					status, err := h.applyGoPlugin(ctx, pluginID, false)
					outcomes[idx] = startOutcome{status: status, err: err}
				}(i, id)
			}
			wg.Wait()
		}
		if err := ctx.Err(); err != nil {
			return
		}
		retry := make([]string, 0)
		retryOutcomes := make([]startOutcome, 0)
		for i, id := range remaining {
			res := outcomes[i]
			if errors.Is(res.err, errGoPluginDependency) {
				retry = append(retry, id)
				retryOutcomes = append(retryOutcomes, res)
				continue
			}
			h.rememberGoPluginStatus(id, res.status, res.err)
		}
		if len(retry) == len(remaining) {
			for i, id := range retry {
				h.rememberGoPluginStatus(id, retryOutcomes[i].status, retryOutcomes[i].err)
			}
			return
		}
		remaining = retry
	}
}

func (h *Host) rememberGoPluginStatus(id, status string, err error) {
	if err != nil {
		zap.L().Warn("Go 插件加载失败", zap.String("plugin_id", id), zap.Error(err))
		if h.goPluginInstance(id) != nil {
			return
		}
		h.mu.Lock()
		if h.goPluginLoadFailures == nil {
			h.goPluginLoadFailures = make(map[string]string)
		}
		h.goPluginLoadFailures[id] = err.Error()
		h.runtimeLoadStatuses[id] = "failed"
		h.mu.Unlock()
		h.notifyStatusChanges()
		return
	}
	h.mu.Lock()
	delete(h.goPluginLoadFailures, id)
	h.mu.Unlock()
	if status == "inactive" {
		h.rememberUnloadedStatuses([]string{id})
	}
}

func (h *Host) openGoPlugin(ctx context.Context, source string, dependencies bool) (*goPlugin, error) {
	h.goPlugins.mu.RLock()
	validate := h.goPlugins.validate
	h.goPlugins.mu.RUnlock()
	if validate != nil {
		if err := validate(source, h.LoadedPluginVersions(), dependencies); err != nil {
			return nil, err
		}
	}
	prepared, err := artifact.Prepare(ctx, source, filepath.Join(h.goPluginRoot(), "data", "plugin_runtime", "go"))
	if err != nil {
		return nil, err
	}
	auth := NewCapabilityAuthorization()
	auth.RegisterPlugin(prepared.ID, prepared.Capabilities)
	p := &goPlugin{prepared: prepared}
	handler := func(ctx context.Context, method string, payload map[string]any) (map[string]any, error) {
		if !p.calls.Load() {
			return nil, errors.New("插件能力只能在生命周期或组件调用中使用")
		}
		switch method {
		case protocol.MethodCapCall:
			capability := payloadText(payload, "capability")
			if ok, reason := auth.Check(prepared.ID, capability); !ok {
				return nil, errors.New(reason)
			}
			value, err := h.InvokeCapability(ctx, prepared.ID, capability, payloadMap(payload, "args"))
			if err != nil {
				return nil, err
			}
			return map[string]any{"result": value}, nil
		case protocol.MethodHostRouteMessage:
			request := protocol.RouteMessagePayload{
				GatewayName:       payloadText(payload, "gateway_name"),
				Message:           payloadMap(payload, "message"),
				RouteMetadata:     payloadMap(payload, "route_metadata"),
				ExternalMessageID: payloadText(payload, "external_message_id"),
				DedupeKey:         payloadText(payload, "dedupe_key"),
			}
			accepted, routeKey, err := h.RouteMessage(ctx, prepared.ID, request)
			if err != nil {
				return nil, err
			}
			return map[string]any{"accepted": accepted, "route_key": routeKey}, nil
		case protocol.MethodHostUpdateMessageGatewayState:
			request := protocol.MessageGatewayStateUpdatePayload{
				GatewayName: payloadText(payload, "gateway_name"),
				Ready:       payloadBool(payload, "ready", false),
				Platform:    payloadText(payload, "platform"),
				AccountID:   payloadText(payload, "account_id"),
				Scope:       payloadText(payload, "scope"),
				Metadata:    payloadMap(payload, "metadata"),
			}
			state, routeKey, err := h.UpdateMessageGatewayStateContext(ctx, prepared.ID, request)
			if err != nil {
				return nil, err
			}
			return map[string]any{"accepted": true, "ready": state.Ready, "route_key": routeKey}, nil
		default:
			return nil, fmt.Errorf("未知的宿主调用 %s", method)
		}
	}
	process, err := artifact.Open(ctx, prepared, handler)
	if err != nil {
		return nil, err
	}
	p.process = process
	if err := h.describeGoPlugin(p); err != nil {
		process.Close()
		return nil, err
	}
	return p, nil
}

func (h *Host) describeGoPlugin(p *goPlugin) error {
	m, meta := p.prepared.Manifest, p.process.Metadata
	p.record = PluginRecord{
		PluginID: m.ID, PluginVersion: m.Version, DisplayName: m.Name, PluginType: m.Type,
		GoArtifactDigest: p.prepared.Digest,
		GoArtifactMode:   string(p.prepared.Mode),
		ConfigSchema:     meta.ConfigSchema, DefaultConfig: goPluginDefaults(meta.DefaultConfig),
		Capabilities: m.Capabilities, ConfigReloadSubscriptions: meta.ConfigScopes,
	}
	for _, component := range meta.Components {
		p.comps = append(p.comps, protocol.ComponentDeclaration{
			Name: component.Name, ComponentType: component.Type, PluginID: m.ID,
			Metadata: component.Metadata, ChatScope: component.ChatScope, Platforms: component.Platforms, AllowedSession: component.AllowedSession,
		})
	}
	if len(meta.DesktopPetButtons) > 0 {
		buttons := make([]protocol.DesktopPetButton, 0, len(meta.DesktopPetButtons))
		for _, button := range meta.DesktopPetButtons {
			buttons = append(buttons, protocol.DesktopPetButton{ID: button.ID, Label: button.Label, Icon: button.Icon, Order: button.Order})
		}
		normalized, err := NormalizeDesktopPetButtons(buttons, "")
		if err != nil {
			return err
		}
		p.record.DesktopPetButtons = normalized
	}
	for _, provider := range meta.LLMProviders {
		p.record.LLMProviders = append(p.record.LLMProviders, protocol.LLMProviderDeclaration{
			ClientType: provider.ClientType, Name: provider.Name, Version: provider.Version, Description: provider.Description,
			Metadata: provider.Metadata, Formats: provider.Formats,
		})
	}
	if err := h.llmProviders.ValidatePluginProviders(m.ID, p.record.LLMProviders); err != nil {
		return err
	}
	if _, err := h.buildHookSubscriptions(p.record, p.comps); err != nil {
		return err
	}
	if _, err := h.buildEventHandlers(p.record, p.comps); err != nil {
		return err
	}
	entries, err := buildAuxiliaryComponents(p.record, p.comps)
	if err != nil {
		return err
	}
	if err := h.components.ValidatePluginComponents(m.ID, entries); err != nil {
		return err
	}
	p.webui, err = ValidateWebUIExtension(meta.WebUI)
	if err != nil {
		return err
	}
	return ValidateWebUIAPIBindings(p.comps, p.webui)
}

// PrepareGoPlugin validates the staged package before the market swaps or stops an installed version.
//
// python_bridge 插件由 Bridge 运行时校验，未连接时明确拒绝，避免误当 Go 产物编译。
func (h *Host) PrepareGoPlugin(ctx context.Context, source string) error {
	h.invalidateGoPluginSourceIndex()
	switch artifact.PackageMode(source) {
	case artifact.ModeNative:
	case artifact.ModePythonBridge:
		if !h.PythonBridgeAvailable() {
			return fmt.Errorf("Python 插件需要 python_bridge 运行时，当前 gRPC Bridge 未启用")
		}
		return nil
	default:
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, goPluginOperationTimeout)
	defer cancel()
	plugin, err := h.openGoPlugin(ctx, source, false)
	if err != nil {
		return err
	}
	defer plugin.process.Close()
	snapshot, err := plugin.inspect(ctx, source, nil, false)
	if err != nil {
		return err
	}
	if snapshot.ConfigError != "" {
		return errors.New(snapshot.ConfigError)
	}
	return nil
}

func (h *Host) applyGoPlugin(ctx context.Context, id string, reload bool) (string, error) {
	if h.shutdownRequestedNow() {
		return "", errors.New("插件宿主正在停止")
	}
	lock, _ := h.goPlugins.operations.LoadOrStore(id, &sync.Mutex{})
	if !lock.(*sync.Mutex).TryLock() {
		return "", fmt.Errorf("插件 %s 正在切换运行状态", id)
	}
	defer lock.(*sync.Mutex).Unlock()
	ctx, cancel := context.WithTimeout(ctx, goPluginOperationTimeout)
	defer cancel()
	if reload {
		h.invalidateGoPluginSourceIndex()
	}
	source := h.goPluginSource(id)
	old := h.goPluginInstance(id)
	if source == "" {
		return "inactive", h.stopGoPlugin(ctx, id, old)
	}
	enabled, err := readCommunityPluginEnabled(ResolvePluginConfigPath(source))
	if err != nil {
		return "config_error", err
	}
	if !enabled {
		return "inactive", h.stopGoPlugin(ctx, id, old)
	}
	if old != nil && !reload {
		return h.updateGoPluginConfig(ctx, old, source)
	}
	if old == nil && h.hasPlugin(id) {
		return "", fmt.Errorf("插件 %s 已由其他实现注册", id)
	}
	candidate, err := h.openGoPlugin(ctx, source, true)
	if err != nil {
		return "", err
	}
	snapshot, err := candidate.inspect(ctx, source, nil, false)
	if err != nil || snapshot.ConfigError != "" {
		candidate.process.Close()
		if err == nil {
			err = errors.New(snapshot.ConfigError)
		}
		return "config_error", err
	}
	if !snapshot.Enabled {
		candidate.process.Close()
		return "inactive", h.stopGoPlugin(ctx, id, old)
	}
	candidate.config = snapshot.NormalizedConfig
	if err := h.replaceGoPlugin(ctx, old, candidate); err != nil {
		candidate.process.Close()
		return "", err
	}
	return "success", nil
}

func (h *Host) replaceGoPlugin(ctx context.Context, old, candidate *goPlugin) error {
	dataDir, err := h.PluginDataDir(candidate.prepared.ID)
	if err != nil {
		dataDir = filepath.Join(h.goPluginRoot(), "data", "plugins", candidate.prepared.ID)
	}
	runtimeDir := filepath.Join(h.goPluginRoot(), "temp", "plugins", candidate.prepared.ID)
	for _, dir := range []string{dataDir, runtimeDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	candidate.dataDir = dataDir
	candidate.runtimeDir = runtimeDir
	if old != nil {
		if err := deactivateGoPlugin(ctx, old); err != nil {
			return err
		}
	}
	if err := candidate.activate(ctx); err != nil {
		return h.restoreGoPlugin(ctx, old, err)
	}
	if err := h.registerGoPlugin(candidate); err != nil {
		_, stopErr := candidate.process.Call(ctx, "plugin.deactivate", nil)
		if old == nil {
			h.UnregisterPlugin(candidate.prepared.ID)
			_ = h.ApplyWebUIExtension(candidate.prepared.ID, nil)
		}
		return h.restoreGoPlugin(ctx, old, errors.Join(err, stopErr))
	}
	if old != nil {
		old.process.Close()
	}
	go h.observeGoPlugin(candidate)
	return nil
}

func (p *goPlugin) activate(ctx context.Context) error {
	p.calls.Store(true)
	_, err := p.process.Call(ctx, "plugin.activate", map[string]any{
		"config_data": p.config, "source_dir": p.prepared.Source, "data_dir": p.dataDir, "runtime_dir": p.runtimeDir,
	})
	if err == nil {
		p.resume()
	} else {
		p.calls.Store(false)
	}
	return err
}

func (h *Host) registerGoPlugin(p *goPlugin) error {
	if _, err := h.ApplyPluginComponents(p.record, p.comps); err != nil {
		return err
	}
	if err := h.ApplyWebUIExtension(p.prepared.ID, p.webui); err != nil {
		return err
	}
	h.setGoPlugin(p.prepared.ID, p)
	h.RegisterPlugin(p.record)
	return nil
}

func (h *Host) restoreGoPlugin(ctx context.Context, old *goPlugin, failure error) error {
	if old == nil {
		return failure
	}
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), goPluginOperationTimeout)
	defer cancel()
	err := old.activate(recovery)
	if err == nil {
		err = h.registerGoPlugin(old)
	}
	if err != nil {
		id := old.prepared.ID
		h.setGoPlugin(id, nil)
		h.UnregisterPlugin(id)
		_ = h.ApplyWebUIExtension(id, nil)
		old.process.Close()
		return errors.Join(failure, fmt.Errorf("恢复旧版本失败: %w", err))
	}
	return failure
}

func deactivateGoPlugin(ctx context.Context, p *goPlugin) error {
	if err := p.drain(ctx); err != nil {
		return err
	}
	if _, err := p.process.Call(ctx, "plugin.deactivate", nil); err != nil {
		p.resume()
		return err
	}
	p.calls.Store(false)
	return nil
}

func (h *Host) stopGoPlugin(ctx context.Context, id string, p *goPlugin) error {
	if p == nil {
		return nil
	}
	if err := deactivateGoPlugin(ctx, p); err != nil {
		return err
	}
	h.setGoPlugin(id, nil)
	h.UnregisterPlugin(id)
	_ = h.ApplyWebUIExtension(id, nil)
	p.process.Close()
	return nil
}

func (h *Host) unloadGoPlugin(ctx context.Context, id string) error {
	lock, _ := h.goPlugins.operations.LoadOrStore(id, &sync.Mutex{})
	if !lock.(*sync.Mutex).TryLock() {
		return fmt.Errorf("插件 %s 正在切换运行状态", id)
	}
	defer lock.(*sync.Mutex).Unlock()
	ctx, cancel := context.WithTimeout(ctx, goPluginOperationTimeout)
	defer cancel()
	h.invalidateGoPluginSourceIndex()
	if err := h.stopGoPlugin(ctx, id, h.goPluginInstance(id)); err != nil {
		return err
	}
	h.rememberGoPluginStatus(id, "inactive", nil)
	return nil
}

// StopGoPlugins drains all installed Go plugins before the bot exits.
func (h *Host) StopGoPlugins(ctx context.Context) error {
	h.goPlugins.mu.RLock()
	var ids []string
	for id := range h.goPlugins.active {
		ids = append(ids, id)
	}
	h.goPlugins.mu.RUnlock()
	var failures []error
	for _, id := range ids {
		if err := h.unloadGoPlugin(ctx, id); err != nil {
			if p := h.goPluginInstance(id); p != nil {
				p.process.Close()
			}
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (h *Host) observeGoPlugin(p *goPlugin) {
	<-p.process.Done()
	id := p.prepared.ID
	lock, _ := h.goPlugins.operations.LoadOrStore(id, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	if h.goPluginInstance(id) != p {
		return
	}
	h.setGoPlugin(id, nil)
	h.UnregisterPlugin(id)
	_ = h.ApplyWebUIExtension(id, nil)
	h.rememberGoPluginStatus(id, "", errors.New("插件进程退出"))
}

func (h *Host) invokeGoPlugin(ctx context.Context, method, id string, args map[string]any, timeoutMS int64) (protocol.Envelope, error) {
	p := h.goPluginInstance(id)
	if p == nil {
		return protocol.Envelope{}, fmt.Errorf("Go 插件 %s 未启用", id)
	}
	release, err := p.lease()
	if err != nil {
		return protocol.Envelope{}, err
	}
	defer release()
	if timeoutMS <= 0 {
		timeoutMS = 30000
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	request := protocol.NewRequestEnvelope(h.NextRequestID(), method, id, args)
	payload, err := p.process.Call(ctx, method, args)
	if err != nil {
		if ctx.Err() != nil {
			return protocol.Envelope{}, ctx.Err()
		}
		return request.MakeErrorResponse(string(protocol.ErrorCodeCapabilityFailed), err.Error(), nil), nil
	}
	return request.MakeResponse(payload, nil), nil
}

var errGoPluginDependency = errors.New("Go 插件依赖尚未加载")

func MissingGoPluginDependency(detail string) error {
	return fmt.Errorf("%w: %s", errGoPluginDependency, detail)
}
