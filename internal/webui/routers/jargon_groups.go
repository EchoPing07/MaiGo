package webuiapi

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/pelletier/go-toml/v2"

	maibotcfg "MaiGo/internal/config/maibot"
	"MaiGo/internal/learners"
	botservices "MaiGo/internal/services"
)

// loadJargonGroupsForWebUI 只读取 bot_config 的黑话共享组，避免依赖完整配置校验
func loadJargonGroupsForWebUI(instanceDir string) ([]maibotcfg.ChatStreamGroup, error) {
	instanceDir = strings.TrimSpace(instanceDir)
	if instanceDir == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(instanceDir, "config", "bot_config.toml"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var doc struct {
		Jargon struct {
			JargonGroups []maibotcfg.ChatStreamGroup `toml:"jargon_groups"`
		} `toml:"jargon"`
	}
	if err := toml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("解析 bot_config.toml: %w", err)
	}
	return doc.Jargon.JargonGroups, nil
}

// jargonTargetMatches 对齐 ChatConfigUtils.target_matches_session 的规则类型判定
func jargonTargetMatches(chat learners.JargonChat, target maibotcfg.TargetItem) bool {
	platform := strings.TrimSpace(target.Platform)
	item := strings.TrimSpace(target.ItemId)
	if platform == "" || item == "" {
		return false
	}
	if platform != "*" && platform != chat.Platform {
		return false
	}
	if item != "*" && item != chat.TargetID {
		return false
	}
	switch strings.TrimSpace(target.RuleType) {
	case "group":
		return chat.IsGroup
	case "private":
		return !chat.IsGroup
	}
	// 非通配目标未声明 rule_type 时按聊天类型两侧都接受
	return platform != "*" && item != "*"
}

// jargonTargetSessionIDs 对齐 get_target_session_ids_with_wildcards：通配必须声明 group/private
func jargonTargetSessionIDs(chats map[string]learners.JargonChat, target maibotcfg.TargetItem) []string {
	platform := strings.TrimSpace(target.Platform)
	item := strings.TrimSpace(target.ItemId)
	if platform == "" || item == "" {
		return nil
	}
	if platform != "*" && item != "*" {
		ids := make([]string, 0, len(chats))
		for id, chat := range chats {
			if jargonTargetMatches(chat, target) {
				ids = append(ids, id)
			}
		}
		return ids
	}
	switch strings.TrimSpace(target.RuleType) {
	case "group", "private":
	default:
		return nil
	}
	ids := make([]string, 0, len(chats))
	for id, chat := range chats {
		if jargonTargetMatches(chat, target) {
			ids = append(ids, id)
		}
	}
	return ids
}

// handleJargonGroups 对齐 GET /api/webui/jargon/groups
func (d Deps) handleJargonGroups(w http.ResponseWriter, r *http.Request) {
	const path = "/api/webui/jargon/groups"
	if !d.requireAuth(w, r) {
		return
	}
	store, ok := d.requireLearnerStore(w, path, "记忆管理器未初始化")
	if !ok {
		return
	}
	chats, err := store.JargonChats(r.Context(), true)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "获取黑话共享组失败: "+err.Error())
		return
	}
	chatByID := make(map[string]learners.JargonChat, len(chats))
	for _, chat := range chats {
		chatByID[chat.SessionID] = chat
	}
	groups := botservices.ListSharingGroups(r.Context())
	data := make([]map[string]any, 0, len(groups))
	isGlobalFlags := make([]bool, 0, len(groups))
	sessionToGroups := make(map[string][]int)
	index := 0
	for _, group := range groups {
		if !group.Enabled || !group.Capabilities["jargon"] {
			continue
		}
		isGlobal := botservices.SharingGroupIsGlobal(group)
		ids := map[string]struct{}{}
		for id := range botservices.SharingResolvedMembers(r.Context(), group) {
			ids[id] = struct{}{}
		}
		resolved := make([]string, 0, len(ids))
		for id := range ids {
			resolved = append(resolved, id)
		}
		sort.Strings(resolved)
		members := make([]map[string]any, 0, len(resolved))
		for _, id := range resolved {
			if chat, exists := chatByID[id]; exists {
				members = append(members, jargonChatToWebUI(chat))
			}
		}
		if !isGlobal {
			for _, id := range resolved {
				sessionToGroups[id] = append(sessionToGroups[id], index)
			}
		}
		data = append(data, map[string]any{
			"id":           group.ID,
			"color":        group.Color,
			"index":        index,
			"name":         group.Name,
			"session_ids":  resolved,
			"members":      members,
			"jargon_count": 0,
			"is_global":    isGlobal,
		})
		isGlobalFlags = append(isGlobalFlags, isGlobal)
		index++
	}
	if len(data) > 0 {
		counts := jargonGroupCounts(r.Context(), d, isGlobalFlags, sessionToGroups)
		for i, count := range counts {
			data[i]["jargon_count"] = count
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": data})
}

// jargonGroupCounts 单次扫描 jargons.session_id_dict 统计各共享组命中的黑话条数，全局组统计全部记录
func jargonGroupCounts(ctx context.Context, d Deps, isGlobalFlags []bool, sessionToGroups map[string][]int) []int {
	counts := make([]int, len(isGlobalFlags))
	if len(isGlobalFlags) == 0 || d.Memory == nil || d.Memory.GetDB() == nil {
		return counts
	}
	var dicts []string
	if err := d.Memory.GetDB().WithContext(ctx).Model(&learners.Jargon{}).Pluck("session_id_dict", &dicts).Error; err != nil {
		return counts
	}
	for i, isGlobal := range isGlobalFlags {
		if isGlobal {
			counts[i] = len(dicts)
		}
	}
	if len(sessionToGroups) == 0 {
		return counts
	}
	hitEpoch := make([]int, len(isGlobalFlags))
	var mapping map[string]any
	for idx, dict := range dicts {
		if dict == "" {
			continue
		}
		clear(mapping)
		if err := sonic.UnmarshalString(dict, &mapping); err != nil {
			continue
		}
		epoch := idx + 1
		for id := range mapping {
			for _, groupIdx := range sessionToGroups[id] {
				if hitEpoch[groupIdx] != epoch {
					hitEpoch[groupIdx] = epoch
					counts[groupIdx]++
				}
			}
		}
	}
	return counts
}
