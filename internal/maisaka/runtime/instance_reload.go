package runtime

import (
	"fmt"

	chatsession "MaiGo/internal/chat/session"
	maibotcfg "MaiGo/internal/config/maibot"
)

// ReloadBotConfigFromDisk 对齐 config_manager.reload_config(changed_scopes=["bot"])。
func (a *Agent) ReloadBotConfigFromDisk() error {
	return a.reloadInstanceConfig(maibotcfg.ReloadScopeBot)
}

// ReloadModelConfigFromDisk 对齐 config_manager.reload_config(changed_scopes=["model"])。
func (a *Agent) ReloadModelConfigFromDisk() error {
	return a.reloadInstanceConfig(maibotcfg.ReloadScopeModel)
}

func (a *Agent) reloadInstanceConfig(scope maibotcfg.ReloadScope) error {
	if a == nil {
		return fmt.Errorf("Agent 未初始化")
	}
	a.instanceMu.RLock()
	holder := a.instanceHolder
	a.instanceMu.RUnlock()
	if holder == nil {
		return fmt.Errorf("实例配置未加载")
	}
	return holder.ReloadFromDisk([]maibotcfg.ReloadScope{scope})
}

// ReleaseDeletedChatSession 对齐 _release_deleted_chat_runtime 的 Agent/chatSessions 部分。
func (a *Agent) ReleaseDeletedChatSession(rec *chatsession.Record) {
	if a == nil || rec == nil || a.chatSessions == nil {
		return
	}
	a.chatSessions.ForgetCachedSession(rec.SessionID)
	groupID, userID := "", ""
	if rec.GroupID != nil {
		groupID = *rec.GroupID
	}
	if rec.UserID != nil {
		userID = *rec.UserID
	}
	a.DropChatSession(rec.IsGroup(), groupID, userID)
}
