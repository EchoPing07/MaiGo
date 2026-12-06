package platformio

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"MaiGo/internal/core/localoperator"
)

const (
	// implicitDefaultAction 未命中任何策略条目时的隐式默认动作
	implicitDefaultAction = defaultActionAllow
)

// supportedChatTypes 策略文件中的聊天类型，按字典序固定遍历顺序
var supportedChatTypes = []ChatType{ChatTypeGroup, ChatTypePrivate}

// internalPlatforms 内置聊天室平台，不属于外部适配器
var internalPlatforms = map[string]struct{}{
	"internal": {},
	"webui":    {},
}

// AdapterIdentity 适配器实例身份，对齐 MaiBot AdapterIdentity
type AdapterIdentity struct {
	AdapterID   string
	PluginID    string
	GatewayName string
	Platform    string
	AccountID   string
	Scope       string
}

// AdapterPolicyResult 适配器名单策略判断结果
type AdapterPolicyResult struct {
	Allowed    bool
	Configured bool
	ChatType   ChatType
	TargetID   string
	ListType   string
	Source     string
	Reason     string
	MatchedIDs []string
}

// ToMap 转换为 API/SDK 友好的字典
func (r AdapterPolicyResult) ToMap() map[string]any {
	matchedIDs := make([]string, len(r.MatchedIDs))
	copy(matchedIDs, r.MatchedIDs)
	return map[string]any{
		"allowed":     r.Allowed,
		"configured":  r.Configured,
		"chat_type":   string(r.ChatType),
		"target_id":   r.TargetID,
		"list_type":   r.ListType,
		"source":      r.Source,
		"reason":      r.Reason,
		"matched_ids": matchedIDs,
	}
}

// AdapterPolicyManager 读取并执行主程序统一适配器黑白名单策略
type AdapterPolicyManager struct {
	policyPath string

	cacheMu   sync.RWMutex
	cacheInit bool
	cacheFile policyFileStamp
	cacheSnap *compiledPolicySnapshot
}

// NewAdapterPolicyManager 创建策略管理器；policyPath 为空时使用实例默认路径
func NewAdapterPolicyManager(policyPath string) (*AdapterPolicyManager, error) {
	path := strings.TrimSpace(policyPath)
	if path == "" {
		defaultPath, err := DefaultAdapterPolicyPath()
		if err != nil {
			return nil, err
		}
		path = defaultPath
	}
	return &AdapterPolicyManager{policyPath: path}, nil
}

// DefaultAdapterPolicyPath 返回实例目录下的 config/adapter_policy.toml
// 对齐 MaiBot get_instance_root()/config/adapter_policy.toml
func DefaultAdapterPolicyPath() (string, error) {
	root := strings.TrimSpace(os.Getenv("MAIBOT_INSTANCE_DIR"))
	if root == "" {
		workingDir, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("解析实例根目录失败: %w", err)
		}
		root = workingDir
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("解析实例根目录失败: %w", err)
	}
	return filepath.Join(absoluteRoot, "config", "adapter_policy.toml"), nil
}

// PolicyPath 返回策略文件路径
func (m *AdapterPolicyManager) PolicyPath() string {
	if m == nil {
		return ""
	}
	return m.policyPath
}

// NormalizeChatType 规范化聊天类型，仅支持 group 与 private
func NormalizeChatType(raw string) (ChatType, error) {
	normalized := ChatType(strings.ToLower(strings.TrimSpace(raw)))
	switch normalized {
	case ChatTypeGroup, ChatTypePrivate:
		return normalized, nil
	default:
		return "", fmt.Errorf("%w: %s", errUnsupportedChatType, raw)
	}
}

// IsInternalPlatform 判断平台是否属于内置聊天室或本地控制台
// 这类平台不能被适配器名单禁用
func IsInternalPlatform(platform string) bool {
	normalized := strings.TrimSpace(platform)
	if normalized == "" {
		return false
	}
	if _, ok := internalPlatforms[normalized]; ok {
		return true
	}
	_, ok := localoperator.LocalPlatformBotIDs[normalized]
	return ok
}

// Evaluate 判断某个聊天目标是否允许通过指定适配器
func (m *AdapterPolicyManager) Evaluate(identity AdapterIdentity, chatType string, targetID string) (AdapterPolicyResult, error) {
	normalizedChatType, err := NormalizeChatType(chatType)
	if err != nil {
		return AdapterPolicyResult{}, err
	}
	normalizedTargetID := strings.TrimSpace(targetID)
	if normalizedTargetID == "" {
		return AdapterPolicyResult{
			Allowed:    false,
			Configured: true,
			ChatType:   normalizedChatType,
			TargetID:   normalizedTargetID,
			Reason:     "missing_target_id",
		}, nil
	}

	// 内置聊天室与本地控制台不属于外部适配器，不能被适配器名单禁用
	if IsInternalPlatform(identity.Platform) {
		return AdapterPolicyResult{
			Allowed:    true,
			Configured: false,
			ChatType:   normalizedChatType,
			TargetID:   normalizedTargetID,
			Source:     "internal_platform",
			Reason:     "internal_platform_exempt",
		}, nil
	}

	snap, err := m.loadCompiledSnapshot()
	if err != nil {
		return AdapterPolicyResult{}, err
	}
	for i := range snap.adapters {
		entry := &snap.adapters[i]
		if !entry.matches(identity) {
			continue
		}
		if entry.disabled {
			return AdapterPolicyResult{
				Allowed:    false,
				Configured: true,
				ChatType:   normalizedChatType,
				TargetID:   normalizedTargetID,
				Source:     "adapter",
				Reason:     reasonAdapterDisabled,
			}, nil
		}
		if cp := entry.byChatType[normalizedChatType]; cp != nil {
			if policyResult, matched := evaluateCompiledPolicy(cp, "adapter", normalizedChatType, normalizedTargetID); matched {
				return policyResult, nil
			}
		}
	}
	if cp := snap.defaults[normalizedChatType]; cp != nil {
		if policyResult, matched := evaluateCompiledPolicy(cp, "defaults", normalizedChatType, normalizedTargetID); matched {
			return policyResult, nil
		}
	}

	return AdapterPolicyResult{
		Allowed:    implicitDefaultAction == defaultActionAllow,
		Configured: false,
		ChatType:   normalizedChatType,
		TargetID:   normalizedTargetID,
		Source:     "implicit_default",
		Reason:     "default_" + implicitDefaultAction,
	}, nil
}

// GetDefaultActions 返回群聊和私聊当前生效的全局默认动作
func (m *AdapterPolicyManager) GetDefaultActions() (map[ChatType]string, error) {
	snap, err := m.loadCompiledSnapshot()
	if err != nil {
		return nil, err
	}
	actions := make(map[ChatType]string, len(supportedChatTypes))
	for _, chatType := range supportedChatTypes {
		action := implicitDefaultAction
		if cp := snap.defaults[chatType]; cp != nil && cp.defaultAction != "" {
			action = cp.defaultAction
		}
		actions[chatType] = action
	}
	return actions, nil
}

type policyFileStamp struct {
	exists  bool
	modTime int64
	size    int64
}

type compiledChatPolicy struct {
	disabled      bool
	denySet       map[string]struct{}
	denyWildcard  bool
	allowSet      map[string]struct{}
	allowWildcard bool
	hasListOrIDs  bool
	defaultAction string
	listType      string
	idsSet        map[string]struct{}
	idsWildcard   bool
}

type compiledAdapterPolicy struct {
	adapterID   string
	pluginID    string
	gatewayName string
	platform    string
	accountID   string
	scope       string
	specificity int
	disabled    bool
	byChatType  map[ChatType]*compiledChatPolicy
}

func (p *compiledAdapterPolicy) matches(identity AdapterIdentity) bool {
	if p.adapterID != "" && p.adapterID != identity.AdapterID {
		return false
	}
	if p.pluginID != "" && p.pluginID != identity.PluginID {
		return false
	}
	if p.gatewayName != "" && p.gatewayName != identity.GatewayName {
		return false
	}
	if p.platform != "" && p.platform != identity.Platform {
		return false
	}
	if p.accountID != "" && p.accountID != identity.AccountID {
		return false
	}
	if p.scope != "" && p.scope != identity.Scope {
		return false
	}
	return p.specificity > 0
}

type compiledPolicySnapshot struct {
	raw      map[string]any
	defaults map[ChatType]*compiledChatPolicy
	adapters []compiledAdapterPolicy
}

func compilePolicySnapshot(policyData map[string]any) *compiledPolicySnapshot {
	snap := &compiledPolicySnapshot{raw: policyData}
	if rawDefaults, ok := policyData[policyDefaultsKey].(map[string]any); ok && rawDefaults != nil {
		snap.defaults = make(map[ChatType]*compiledChatPolicy, len(supportedChatTypes))
		for _, chatType := range supportedChatTypes {
			if chatPolicy, ok := rawDefaults[string(chatType)].(map[string]any); ok {
				snap.defaults[chatType] = compileChatPolicy(chatPolicy)
			}
		}
	}
	if rawAdapters, ok := policyData[policyAdaptersKey].([]any); ok && len(rawAdapters) > 0 {
		adapters := make([]compiledAdapterPolicy, 0, len(rawAdapters))
		for _, rawItem := range rawAdapters {
			item, ok := rawItem.(map[string]any)
			if !ok {
				continue
			}
			entry := compileAdapterPolicy(item)
			if entry.specificity == 0 {
				continue
			}
			adapters = append(adapters, entry)
		}
		// 同等 specificity 保持策略文件中的原始顺序
		sort.SliceStable(adapters, func(i, j int) bool {
			return adapters[i].specificity > adapters[j].specificity
		})
		snap.adapters = adapters
	}
	return snap
}

func compileAdapterPolicy(item map[string]any) compiledAdapterPolicy {
	entry := compiledAdapterPolicy{
		adapterID:   strings.TrimSpace(policyStringValue(item[policyAdapterIDKey])),
		pluginID:    strings.TrimSpace(policyStringValue(item[policyPluginIDKey])),
		gatewayName: strings.TrimSpace(policyStringValue(item[policyGatewayNameKey])),
		platform:    strings.TrimSpace(policyStringValue(item[policyPlatformKey])),
		accountID:   strings.TrimSpace(policyStringValue(item[policyAccountIDKey])),
		scope:       strings.TrimSpace(policyStringValue(item[policyScopeKey])),
		disabled:    policyBoolValue(item[policyDisabledKey]),
	}
	for _, value := range [6]string{entry.adapterID, entry.pluginID, entry.gatewayName, entry.platform, entry.accountID, entry.scope} {
		if value != "" {
			entry.specificity++
		}
	}
	if entry.specificity == 0 || entry.disabled {
		return entry
	}
	var byChatType map[ChatType]*compiledChatPolicy
	for _, chatType := range supportedChatTypes {
		if chatPolicy, ok := item[string(chatType)].(map[string]any); ok {
			if byChatType == nil {
				byChatType = make(map[ChatType]*compiledChatPolicy, len(supportedChatTypes))
			}
			byChatType[chatType] = compileChatPolicy(chatPolicy)
		}
	}
	entry.byChatType = byChatType
	return entry
}

func compileChatPolicy(policy map[string]any) *compiledChatPolicy {
	cp := &compiledChatPolicy{
		disabled: policyBoolValue(policy[policyDisabledKey]),
	}
	action := strings.ToLower(policyStringValue(policy[policyDefaultActionKey]))
	if isSupportedDefaultAction(action) {
		cp.defaultAction = action
	}
	if cp.disabled {
		return cp
	}
	disabledList := normalizeIDList(policy[policyDisabledIDsKey])
	var disabledSet map[string]struct{}
	if len(disabledList) > 0 {
		disabledSet = make(map[string]struct{}, len(disabledList))
		for _, id := range disabledList {
			disabledSet[id] = struct{}{}
		}
	}
	cp.denySet, cp.denyWildcard = buildPolicyIDSet(policy[policyDenyIDsKey], disabledSet)
	cp.allowSet, cp.allowWildcard = buildPolicyIDSet(policy[policyAllowIDsKey], disabledSet)

	cp.hasListOrIDs = hasPolicyKey(policy, policyListTypeKey) || hasPolicyKey(policy, policyIDsKey)
	if !cp.hasListOrIDs {
		return cp
	}
	listType := strings.ToLower(policyStringValue(policy[policyListTypeKey]))
	if listType != listTypeWhitelist && listType != listTypeBlacklist {
		listType = listTypeWhitelist
	}
	cp.listType = listType
	cp.idsSet, cp.idsWildcard = buildPolicyIDSet(policy[policyIDsKey], nil)
	return cp
}

func buildPolicyIDSet(value any, excluded map[string]struct{}) (map[string]struct{}, bool) {
	ids := normalizeIDList(value)
	if len(ids) == 0 {
		return nil, false
	}
	set := make(map[string]struct{}, len(ids))
	wildcard := false
	for _, id := range ids {
		if _, skip := excluded[id]; skip {
			continue
		}
		if id == "*" {
			wildcard = true
		}
		set[id] = struct{}{}
	}
	if len(set) == 0 {
		return nil, false
	}
	return set, wildcard
}

// evaluateCompiledPolicy 求值编译后的单条策略；返回 false 表示该条策略对本聊天类型不生效
func evaluateCompiledPolicy(cp *compiledChatPolicy, source string, chatType ChatType, targetID string) (AdapterPolicyResult, bool) {
	if cp.disabled {
		return AdapterPolicyResult{
			Allowed:    false,
			Configured: true,
			ChatType:   chatType,
			TargetID:   targetID,
			Source:     source,
			Reason:     reasonAdapterDisabled,
		}, true
	}

	if cp.denyWildcard {
		return AdapterPolicyResult{
			Allowed:    false,
			Configured: true,
			ChatType:   chatType,
			TargetID:   targetID,
			ListType:   listTypeOverride,
			Source:     source,
			Reason:     reasonMatchedDenyOverride,
			MatchedIDs: []string{"*"},
		}, true
	}
	if _, ok := cp.denySet[targetID]; ok {
		return AdapterPolicyResult{
			Allowed:    false,
			Configured: true,
			ChatType:   chatType,
			TargetID:   targetID,
			ListType:   listTypeOverride,
			Source:     source,
			Reason:     reasonMatchedDenyOverride,
			MatchedIDs: []string{targetID},
		}, true
	}

	if cp.allowWildcard {
		return AdapterPolicyResult{
			Allowed:    true,
			Configured: true,
			ChatType:   chatType,
			TargetID:   targetID,
			ListType:   listTypeOverride,
			Source:     source,
			Reason:     reasonMatchedAllowOverride,
			MatchedIDs: []string{"*"},
		}, true
	}
	if _, ok := cp.allowSet[targetID]; ok {
		return AdapterPolicyResult{
			Allowed:    true,
			Configured: true,
			ChatType:   chatType,
			TargetID:   targetID,
			ListType:   listTypeOverride,
			Source:     source,
			Reason:     reasonMatchedAllowOverride,
			MatchedIDs: []string{targetID},
		}, true
	}

	if !cp.hasListOrIDs {
		if cp.defaultAction == "" {
			return AdapterPolicyResult{}, false
		}
		return AdapterPolicyResult{
			Allowed:    cp.defaultAction == defaultActionAllow,
			Configured: true,
			ChatType:   chatType,
			TargetID:   targetID,
			ListType:   listTypeDefault,
			Source:     source,
			Reason:     "default_" + cp.defaultAction,
		}, true
	}

	var matched []string
	targetMatched := false
	if cp.idsWildcard {
		targetMatched = true
		matched = []string{"*"}
	} else if _, ok := cp.idsSet[targetID]; ok {
		targetMatched = true
		matched = []string{targetID}
	} else {
		matched = []string{}
	}

	var allowed bool
	var reason string
	if cp.listType == listTypeWhitelist {
		allowed = targetMatched
		reason = reasonNotInWhitelist
		if allowed {
			reason = reasonMatchedWhitelist
		}
	} else {
		allowed = !targetMatched
		reason = reasonNotInBlacklist
		if !allowed {
			reason = reasonMatchedBlacklist
		}
	}

	return AdapterPolicyResult{
		Allowed:    allowed,
		Configured: true,
		ChatType:   chatType,
		TargetID:   targetID,
		ListType:   cp.listType,
		Source:     source,
		Reason:     reason,
		MatchedIDs: matched,
	}, true
}

// adapterPolicyMatches 判断策略条目是否可能命中指定身份
func adapterPolicyMatches(policy map[string]any, identity AdapterIdentity) bool {
	adapterID := strings.TrimSpace(policyStringValue(policy[policyAdapterIDKey]))
	pluginID := strings.TrimSpace(policyStringValue(policy[policyPluginIDKey]))
	gatewayName := strings.TrimSpace(policyStringValue(policy[policyGatewayNameKey]))
	platform := strings.TrimSpace(policyStringValue(policy[policyPlatformKey]))
	accountID := strings.TrimSpace(policyStringValue(policy[policyAccountIDKey]))
	scope := strings.TrimSpace(policyStringValue(policy[policyScopeKey]))

	if adapterID != "" && adapterID != identity.AdapterID {
		return false
	}
	if pluginID != "" && pluginID != identity.PluginID {
		return false
	}
	if gatewayName != "" && gatewayName != identity.GatewayName {
		return false
	}
	if platform != "" && platform != identity.Platform {
		return false
	}
	if accountID != "" && accountID != identity.AccountID {
		return false
	}
	if scope != "" && scope != identity.Scope {
		return false
	}
	return adapterID != "" || pluginID != "" || gatewayName != "" || platform != "" || accountID != "" || scope != ""
}

// adapterPolicySpecificity 计算策略条目的身份字段命中数量
func adapterPolicySpecificity(policy map[string]any) int {
	score := 0
	for _, key := range policyIdentityKeys {
		if strings.TrimSpace(policyStringValue(policy[key])) != "" {
			score++
		}
	}
	return score
}

// identityToPolicyMatch 将身份转换为可写入策略文件的身份字段
func identityToPolicyMatch(identity AdapterIdentity) map[string]string {
	candidates := map[string]string{
		policyAdapterIDKey:   identity.AdapterID,
		policyPluginIDKey:    identity.PluginID,
		policyGatewayNameKey: identity.GatewayName,
		policyPlatformKey:    identity.Platform,
		policyAccountIDKey:   identity.AccountID,
		policyScopeKey:       identity.Scope,
	}
	policyMatch := make(map[string]string, len(candidates))
	for key, value := range candidates {
		normalized := strings.TrimSpace(value)
		if normalized != "" {
			policyMatch[key] = normalized
		}
	}
	return policyMatch
}

// resolveTypedPolicy 取出某聊天类型的策略表副本
func resolveTypedPolicy(rawPolicy map[string]any, chatType ChatType) map[string]any {
	chatPolicy, ok := rawPolicy[string(chatType)].(map[string]any)
	if !ok {
		return nil
	}
	typedPolicy := make(map[string]any, len(chatPolicy))
	for key, value := range chatPolicy {
		typedPolicy[key] = value
	}
	return typedPolicy
}

var (
	adapterPolicyOnce    sync.Once
	adapterPolicyManager *AdapterPolicyManager
	adapterPolicyErr     error
)

// GetAdapterPolicyManager 返回全局适配器策略管理器
func GetAdapterPolicyManager() (*AdapterPolicyManager, error) {
	adapterPolicyOnce.Do(func() {
		adapterPolicyManager, adapterPolicyErr = NewAdapterPolicyManager("")
	})
	return adapterPolicyManager, adapterPolicyErr
}
