package runtime

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"MaiGo/internal/common/data_models/messagecomponent"
	"MaiGo/internal/common/database"
	"MaiGo/internal/maisaka"
	maisakactx "MaiGo/internal/maisaka/context"
	"MaiGo/internal/platform_io/drivers/onebot"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/eino/schema"
)

// restoreSessions 先恢复持久化工作集，没有工作集时才回退到最近原文
func (a *Agent) restoreSessions() error {
	groupIDs, err := a.memory.ListActiveGroupIDs(a.ctx)
	if err != nil {
		return fmt.Errorf("读取可恢复群聊失败: %w", err)
	}
	for _, groupID := range groupIDs {
		if err := a.restoreTranscriptSession(memory.ConversationKindGroup, groupID); err != nil {
			return fmt.Errorf("恢复群 %d 工作集失败: %w", groupID, err)
		}
	}
	privateTargets, err := a.memory.ListConversationTargets(a.ctx, memory.ConversationKindPrivate, true)
	if err != nil {
		return fmt.Errorf("读取可恢复私聊失败: %w", err)
	}
	for _, target := range privateTargets {
		if err := a.restoreTranscriptSession(memory.ConversationKindPrivate, target.TargetID); err != nil {
			return fmt.Errorf("恢复好友 %d 工作集失败: %w", target.TargetID, err)
		}
	}
	return nil
}

// restoreContextLimit 启动恢复与主动回填同源的可见条数上限
func (a *Agent) restoreContextLimit(kind string) int {
	return maisaka.ContextRestoreLimit(a.maisakaMaxContextSize(kind == memory.ConversationKindGroup))
}

// restoreTranscriptSession 读取检查点、保留尾部和工作集 pending
func (a *Agent) restoreTranscriptSession(kind string, targetID int64) error {
	session := a.sessions.get(kind, targetID)
	sessionID, sessionName, includeChatID := a.plannerSessionInfo(session)
	checkpoint, err := a.memory.GetCheckpoint(a.ctx, kind, targetID)
	if err != nil {
		return err
	}
	var after uint64
	if checkpoint != nil && checkpoint.ThroughVisibleSeq != nil {
		after = *checkpoint.ThroughVisibleSeq
	}
	limit := a.restoreContextLimit(kind)
	visible, err := a.memory.VisibleTranscript(a.ctx, kind, targetID, after, limit)
	if err != nil {
		return err
	}
	pending, err := a.memory.PendingInputs(a.ctx, kind, targetID)
	if err != nil {
		return err
	}
	pendingReferences, err := a.memory.PendingReferences(a.ctx, kind, targetID)
	if err != nil {
		return err
	}
	if len(visible) == 0 && len(pending) == 0 && len(pendingReferences) == 0 {
		// checkpoint 覆盖了全部可见条目时，磁盘上的工作集处于「已消费」状态；
		// 进程刚启动时内存工作集为空，直接返回会让模型看不到任何聊天记录。
		// 对齐 Python _restore_recent_context_from_db：内存为空就补最近窗口。
		logs, getErr := a.memory.GetRecentMessagesScope(a.ctx, kind, targetID, 0, limit, 0)
		if getErr != nil {
			return getErr
		}
		a.restoreSession(kind, targetID, trimRestoreMessages(logs, limit))
		return nil
	}

	visibleRows, deferred := splitRestoredEntries(visible)
	toolCalls := map[string]bool{}
	for _, entry := range visible {
		if entry.EntryKind == "tool" {
			toolCalls[toolCallKey(entry.RunID, entry.ToolCallID)] = true
		}
	}
	assistantEntries := make([]memory.TranscriptEntry, 0, len(visibleRows)+len(deferred))
	assistantEntries = append(assistantEntries, visibleRows...)
	assistantEntries = append(assistantEntries, deferred...)
	missing, err := a.collectMissingToolResults(session, assistantEntries, toolCalls)
	if err != nil {
		return err
	}

	for _, entry := range visibleRows {
		if entry.EntryKind != "user" {
			if err := a.restoreSeenEntry(session, &entry, missing); err != nil {
				return err
			}
			continue
		}
		if entry.MessageLogID == nil {
			continue
		}
		log, getErr := a.memory.GetMessageLogByInternalID(*entry.MessageLogID)
		if getErr != nil {
			continue
		}
		msg := a.conversationMessageFromLog(*log)
		if msg == nil {
			continue
		}
		payload := restoreUserPayload(entry.Payload, msg, sessionID, sessionName, includeChatID)
		// transcript 不存图片字节，恢复也不预加载：历史图片按 mediaRefs 在需要时读取，
		// 否则每条带图消息都会把 base64 常驻到会话工作集里
		session.RestoreUser(msg, log.ID, log.MediaRefs, entry.ID, valueOrZero(entry.VisibleSeq), true, payload)
	}

	unvisible := append([]memory.TranscriptEntry(nil), deferred...)
	unvisible = append(unvisible, pendingReferences...)
	sort.SliceStable(unvisible, func(i, j int) bool { return unvisible[i].ID < unvisible[j].ID })
	for _, entry := range unvisible {
		if entry.EntryKind == "internal_reference" {
			var payload schema.AgenticMessage
			if sonic.Unmarshal(entry.Payload, &payload) != nil {
				continue
			}
			var receipt memory.ReferenceReceipt
			if raw, ok := payload.Extra["reference_receipts"]; ok {
				data, _ := sonic.Marshal(raw)
				_ = sonic.Unmarshal(data, &receipt)
			}
			session.RestorePendingReference(&payload, entry.ID, &receipt)
			continue
		}
		if err := a.restoreSeenEntry(session, &entry, missing); err != nil {
			return err
		}
	}

	for _, entry := range pending {
		if entry.InputSeq == nil {
			continue
		}
		if entry.EntryKind == "agent_message" {
			var payload schema.AgenticMessage
			if sonic.Unmarshal(entry.Payload, &payload) == nil {
				session.RestorePendingAgentMessage(&payload, entry.ID)
			}
			continue
		}
		if entry.EntryKind == "observation" {
			var payload schema.AgenticMessage
			if sonic.Unmarshal(entry.Payload, &payload) == nil {
				session.RestorePendingObservation(&payload, entry.ID)
			}
			continue
		}
		if entry.MessageLogID == nil {
			continue
		}
		log, getErr := a.memory.GetMessageLogByInternalID(*entry.MessageLogID)
		if getErr != nil {
			continue
		}
		msg := a.conversationMessageFromLog(*log)
		if msg == nil {
			continue
		}
		payload := restoreUserPayload(entry.Payload, msg, sessionID, sessionName, includeChatID)
		session.RestoreUser(msg, log.ID, log.MediaRefs, entry.ID, 0, false, payload)
	}
	return nil
}

func restoreUserPayload(raw []byte, msg *onebot.ConversationMessage, sessionID, sessionName string, includeChatID bool) *schema.AgenticMessage {
	var payload schema.AgenticMessage
	if sonic.Unmarshal(raw, &payload) != nil {
		return msgToPayloadWithSession(msg, sessionID, sessionName, includeChatID)
	}
	sender, content := plannerReplyDetails(msg.Reply)
	summary := maisakactx.FormatPlannerQuoteSummary(sender, content)
	if summary == "" {
		return &payload
	}
	for _, block := range payload.ContentBlocks {
		if block == nil || block.UserInputText == nil {
			continue
		}
		text := block.UserInputText
		start := strings.Index(text.Text, "<message ")
		if start < 0 {
			continue
		}
		end := strings.Index(text.Text[start:], ">")
		if end < 0 {
			continue
		}
		end += start + 1
		header, body := text.Text[:end], strings.TrimPrefix(text.Text[end:], "\n")
		if !strings.HasPrefix(body, summary) {
			text.Text = header + "\n" + summary + stripReplyMarkerFromBody(msg, body)
		}
		break
	}
	return &payload
}

func splitRestoredEntries(entries []memory.TranscriptEntry) (visible, deferred []memory.TranscriptEntry) {
	for _, entry := range entries {
		if entry.VisibleSeq == nil {
			deferred = append(deferred, entry)
			continue
		}
		visible = append(visible, entry)
	}
	return visible, deferred
}

// collectMissingToolResults 为缺少回执的 assistant 工具调用补 not_executed 行
func (a *Agent) collectMissingToolResults(session *Session, entries []memory.TranscriptEntry, toolCalls map[string]bool) (map[uint][]*memory.TranscriptEntry, error) {
	missing := map[uint][]*memory.TranscriptEntry{}
	for _, entry := range entries {
		if entry.EntryKind != "assistant" {
			continue
		}
		var message schema.AgenticMessage
		if sonic.Unmarshal(entry.Payload, &message) != nil {
			continue
		}
		for _, block := range message.ContentBlocks {
			if block == nil || block.FunctionToolCall == nil {
				continue
			}
			call := block.FunctionToolCall
			key := toolCallKey(entry.RunID, call.CallID)
			if toolCalls[key] {
				continue
			}
			assistantID := entry.ID
			toolEntry, created, err := session.AppendNotExecutedTool(a.ctx, entry.RunID, call.CallID, call.Name)
			if err != nil {
				return nil, err
			}
			toolCalls[key] = true
			if created && toolEntry != nil {
				missing[assistantID] = append(missing[assistantID], toolEntry)
			}
		}
	}
	return missing, nil
}

func (a *Agent) restoreSeenEntry(session *Session, entry *memory.TranscriptEntry, missing map[uint][]*memory.TranscriptEntry) error {
	if entry.EntryKind == "tool" && (entry.ToolStatus == "running" || entry.ToolStatus == "planned") {
		if err := session.RepairToolTranscript(a.ctx, entry, "unknown", "工具执行因进程退出而中断，没有可复用结果，请勿自动重放。"); err != nil {
			return err
		}
	}
	var message schema.AgenticMessage
	if sonic.Unmarshal(entry.Payload, &message) == nil {
		session.AppendSeenMessage(&message, entry.ID, valueOrZero(entry.VisibleSeq))
	}
	for _, extra := range missing[entry.ID] {
		var repaired schema.AgenticMessage
		if sonic.Unmarshal(extra.Payload, &repaired) == nil {
			session.AppendSeenMessage(&repaired, extra.ID, 0)
		}
	}
	return nil
}

func toolCallKey(runID, callID string) string {
	return runID + "\x00" + callID
}

func valueOrZero(value *uint64) uint64 {
	if value == nil {
		return 0
	}
	return *value
}

// fillSeenFromLogs 把最近窗口直接接进内存工作集，不写 transcript
//
// 只在 transcript 已有历史时使用：这些消息早已落库，重复 seed 会违反唯一约束，
// 但内存工作集必须补齐，否则重启后的首个请求看不到任何聊天记录。
func (a *Agent) fillSeenFromLogs(session *Session, logs []memory.MessageLog, users map[uint]*sessionUser, selfID int64) {
	if session == nil || len(logs) == 0 {
		return
	}
	sessionID, sessionName, includeChatID := a.plannerSessionInfo(session)
	botName := a.botName()
	session.mu.Lock()
	defer session.mu.Unlock()
	for _, log := range logs {
		if log.UserID == selfID {
			payload := a.assistantHistoryMessage(log, botName, sessionID, sessionName, includeChatID)
			if payload == nil {
				continue
			}
			session.seen = append(session.seen, sessionEntry{msg: payload})
			continue
		}
		user := users[log.ID]
		if user == nil {
			continue
		}
		session.seen = append(session.seen, sessionEntry{user: user, msg: user.Msg})
	}
}

// restoreSession 在缺少工作集时把近期原文接成可见工作集，不伪造工具轨迹
func (a *Agent) restoreSession(kind string, targetID int64, logs []memory.MessageLog) {
	if len(logs) == 0 {
		return
	}
	session := a.sessions.get(kind, targetID)
	seeds := make([]memory.TranscriptSeed, 0, len(logs))
	users := map[uint]*sessionUser{}
	selfID := a.SelfID()
	botName := a.botName()
	sessionID, sessionName, includeChatID := a.plannerSessionInfo(session)
	for _, log := range logs {
		var payloadMessage *schema.AgenticMessage
		if log.UserID == selfID {
			payloadMessage = a.assistantHistoryMessage(log, botName, sessionID, sessionName, includeChatID)
			if payloadMessage == nil {
				continue
			}
		} else {
			msg := a.conversationMessageFromLog(log)
			payloadMessage = msgToPayloadWithSession(msg, sessionID, sessionName, includeChatID)
			if payloadMessage == nil {
				continue
			}
			session.mu.Lock()
			user := session.newUserLocked(msg, log.ID, log.MediaRefs)
			session.mu.Unlock()
			payloadMessage = user.Msg
			users[log.ID] = user
		}
		payload, err := sonic.Marshal(payloadMessage)
		if err != nil {
			continue
		}
		entryKind := "user"
		if log.UserID == selfID {
			entryKind = "assistant"
		}
		seeds = append(seeds, memory.TranscriptSeed{EntryKind: entryKind, MessageLogID: log.ID, Payload: payload, CreatedAt: log.Timestamp})
	}
	entries, created, err := a.memory.SeedTranscriptIfEmpty(a.ctx, kind, targetID, seeds)
	if err != nil {
		return
	}
	if !created {
		// transcript 已有历史（例如进程重启）：不再重复 seed，但必须把最近窗口
		// 灌进内存工作集，否则首个请求的上下文为空。对齐 Python 的启动恢复语义。
		a.fillSeenFromLogs(session, logs, users, selfID)
		return
	}
	// 对齐 Python _restore_recent_context_from_db：恢复历史后追加一条离线间隔提示
	if reference := buildContextRestoreReferenceMessage(logs[len(logs)-1].Timestamp, time.Now()); reference != nil {
		session.mu.Lock()
		session.seen = append(session.seen, sessionEntry{msg: reference})
		session.mu.Unlock()
	}
	for _, entry := range entries {
		if entry.EntryKind == "user" {
			var logID uint
			if entry.MessageLogID != nil {
				logID = *entry.MessageLogID
			}
			user := users[logID]
			if user == nil {
				continue
			}
			user.TranscriptID = entry.ID
			session.mu.Lock()
			session.seen = append(session.seen, sessionEntry{user: user, msg: user.Msg, transcriptID: entry.ID, visibleSeq: valueOrZero(entry.VisibleSeq)})
			session.mu.Unlock()
			continue
		}
		var message schema.AgenticMessage
		if sonic.Unmarshal(entry.Payload, &message) == nil {
			session.AppendSeenMessage(&message, entry.ID, valueOrZero(entry.VisibleSeq))
		}
	}
}

// trimRestoreMessages 回退路径按条数取尾，与 VisibleTranscript / ProactiveContextRestoreLimit 同源
func trimRestoreMessages(logs []memory.MessageLog, limit int) []memory.MessageLog {
	if limit < 1 {
		limit = 1
	}
	if len(logs) <= limit {
		return logs
	}
	return logs[len(logs)-limit:]
}

func (a *Agent) assistantHistoryMessage(log memory.MessageLog, botName, sessionID, sessionName string, includeChatID bool) *schema.AgenticMessage {
	body := strings.TrimSpace(log.ProcessedPlainText)
	if body == "" && len(log.MediaRefs) > 0 {
		if log.IsEmoji {
			body = "[表情包]"
		} else {
			body = "[图片]"
		}
	}
	if body == "" {
		return nil
	}
	speaker := strings.TrimSpace(firstNonEmptyString(log.UserCardname, log.UserNickname, botName, strconv.FormatInt(log.UserID, 10)))
	messageID := strings.TrimSpace(log.ExternalMessageID)
	if messageID == "" && log.MessageID != 0 {
		messageID = strconv.FormatInt(log.MessageID, 10)
	}
	var quoteIDs []string
	var quoteSender, quoteContent string
	if log.ReplyTo != nil && *log.ReplyTo != 0 {
		quoteID := strconv.FormatInt(*log.ReplyTo, 10)
		quoteIDs = []string{quoteID}
		if a != nil && a.memory != nil {
			if replyLog, err := a.memory.WithContext(a.ctx).GetMessageLogByScope(log.ConversationKind, log.TargetID, *log.ReplyTo); err == nil && replyLog != nil {
				quoteSender = firstNonEmptyString(strings.TrimSpace(replyLog.UserCardname), strings.TrimSpace(replyLog.UserNickname), strconv.FormatInt(replyLog.UserID, 10))
				quoteContent = strings.TrimSpace(replyLog.ProcessedPlainText)
				if ext := strings.TrimSpace(replyLog.ExternalMessageID); ext != "" {
					quoteID = ext
					quoteIDs = []string{ext}
				}
			}
		}
	}
	savedReply := messageLogReply(log)
	savedQuoteSender, savedQuoteContent := plannerReplyDetails(savedReply)
	body = stripReplyMarkerFromBody(&onebot.ConversationMessage{Reply: savedReply}, body)
	prefix := maisakactx.BuildPlannerPrefix(maisakactx.PlannerPrefixInput{
		Timestamp:        log.Timestamp,
		UserName:         speaker,
		GroupCard:        strings.TrimSpace(log.UserCardname),
		MessageID:        messageID,
		ChatID:           sessionID,
		ChatName:         sessionName,
		QuoteIDs:         quoteIDs,
		QuoteSender:      savedQuoteSender,
		QuoteContent:     savedQuoteContent,
		IncludeMessageID: messageID != "",
		IncludeChatID:    includeChatID,
		IsSelfMessage:    true,
	})
	visibleText := maisakactx.FormatSpeakerContent(speaker, body, &log.Timestamp, messageID)
	msg := schema.UserAgenticMessage(prefix + body)
	extra := map[string]any{
		"source":            maisaka.SourceGuidedReply,
		"source_kind":       maisaka.SourceGuidedReply,
		"message_id":        messageID,
		"sender_id":         log.UserID,
		"sender_name":       speaker,
		"nickname":          speaker,
		"visible_text":      visibleText,
		"visible_body":      body,
		"timestamp_unix_ms": log.Timestamp.UnixMilli(),
	}
	if len(quoteIDs) > 0 {
		extra["reply_to"] = quoteIDs[0]
		extra["quote_ids"] = quoteIDs
	}
	if quoteSender != "" {
		extra["quote_sender"] = quoteSender
	}
	if quoteContent != "" {
		extra["quote_content"] = quoteContent
	}
	msg.Extra = extra
	return attachDeferredMediaBlocks(msg, log.MediaRefs)
}

func msgToPayload(msg *onebot.ConversationMessage) *schema.AgenticMessage {
	return msgToPayloadWithSession(msg, "", "", false)
}

// msgToPayloadWithSession 按 Planner 前缀格式构造用户消息
// 对齐 Python src/maisaka/context/planner_messages.py:17-84 与 history.py:23-38：
// 前缀拼在正文之前，属性顺序 msg_id → session_id/chat_name → quote → time → user → group_card → is_self_message
func msgToPayloadWithSession(msg *onebot.ConversationMessage, sessionID, sessionName string, includeChatID bool) *schema.AgenticMessage {
	if msg == nil {
		return nil
	}
	rawBody := strings.TrimSpace(msg.FinalContent)
	if rawBody == "" {
		rawBody = strings.TrimSpace(msg.Content)
	}
	cleanBody := stripReplyMarkerFromBody(msg, rawBody)
	messageID := strconv.FormatInt(msg.MessageID, 10)
	if msg.MessageID == 0 {
		if noticeID := onebot.NoticeIDFromMessage(msg); noticeID != "" {
			messageID = noticeID
		}
	}
	speaker := firstNonEmptyString(strings.TrimSpace(msg.GroupCard), strings.TrimSpace(msg.Nickname), strconv.FormatInt(msg.UserID, 10))
	visibleText := ""
	if !msg.IsNotify && cleanBody != "" {
		visibleText = maisakactx.FormatSpeakerContent(speaker, cleanBody, &msg.Time, messageID)
	}
	prefix := plannerPrefixForMessage(msg, sessionID, sessionName, includeChatID, false)
	message := schema.UserAgenticMessage(prefix + cleanBody)
	message.Extra = map[string]any{
		"source_kind":         maisaka.SourceUser,
		"message_id":          messageID,
		"sender_id":           msg.UserID,
		"sender_name":         msg.Nickname,
		"nickname":            msg.Nickname,
		"visible_text":        visibleText,
		"visible_body":        cleanBody,
		"timestamp_unix_ms":   msg.Time.UnixMilli(),
		"received_at_unix_ms": msg.ReceivedAt.UnixMilli(),
		"is_mentioned":        msg.IsMentioned,
		"is_notify":           msg.IsNotify,
	}
	if quoteIDs := plannerQuoteIDs(msg); len(quoteIDs) > 0 {
		message.Extra["reply_to"] = quoteIDs[0]
		message.Extra["quote_ids"] = quoteIDs
	}
	if sender, content := plannerReplyDetails(msg.Reply); sender != "" || content != "" {
		message.Extra["quote_sender"] = sender
		message.Extra["quote_content"] = content
	}
	return message
}

// conversationMessageFromLog 恢复消息时补齐引用目标的发送者，供自动参考选择
func (a *Agent) conversationMessageFromLog(log memory.MessageLog) *onebot.ConversationMessage {
	msg := messageLogToSessionMessage(log)
	if msg == nil {
		return nil
	}
	a.noteConversationPlatform(msg)
	a.rememberExternalIdentities(msg)
	if log.ReplyTo == nil || msg.Reply.SenderID != 0 || msg.Reply.ExternalSenderID != "" {
		return msg
	}
	reply, err := a.memory.WithContext(a.ctx).GetMessageLogByScope(log.ConversationKind, log.TargetID, *log.ReplyTo)
	if err == nil && reply != nil {
		msg.Reply.SenderID = reply.UserID
	}
	return msg
}

// messageLogToSessionMessage 把消息库记录转成会话消息
func messageLogToSessionMessage(log memory.MessageLog) *onebot.ConversationMessage {
	return &onebot.ConversationMessage{
		Platform:          log.Platform,
		AccountID:         log.AccountID,
		Scope:             log.Scope,
		MessageID:         log.MessageID,
		ConversationKind:  log.ConversationKind,
		TargetID:          log.TargetID,
		UserID:            log.UserID,
		ExternalMessageID: log.ExternalMessageID,
		ExternalTargetID:  log.ExternalTargetID,
		ExternalUserID:    log.ExternalUserID,
		Nickname:          log.UserNickname,
		Content:           log.ProcessedPlainText,
		FinalContent:      log.ProcessedPlainText,
		IsMentioned:       log.IsMentioned,
		IsNotify:          strings.HasPrefix(log.ExternalMessageID, "napcat-notice-"),
		Time:              log.Timestamp,
		Reply:             messageLogReply(log),
	}
}

func messageLogReply(log memory.MessageLog) *onebot.ReplyInfo {
	if log.ReplyTo == nil {
		return nil
	}
	reply := &onebot.ReplyInfo{MessageID: *log.ReplyTo}
	if sequence, err := messagecomponent.DecodeDBRecord(log.RawContent); err == nil && sequence != nil {
		for _, component := range sequence.Components {
			saved, ok := component.(messagecomponent.ReplyComponent)
			if !ok {
				continue
			}
			reply.ExternalMessageID = saved.TargetMessageID
			reply.ExternalSenderID = commonValue(saved.SenderID)
			reply.SenderID, _ = strconv.ParseInt(reply.ExternalSenderID, 10, 64)
			reply.Nickname = commonValue(saved.SenderNickname)
			reply.GroupCard = commonValue(saved.SenderCardname)
			reply.Content = commonValue(saved.TargetContent)
			break
		}
	}
	sender, content, _, ok := splitStoredReplyMarker(log.ProcessedPlainText)
	if ok {
		if reply.Nickname == "" && reply.GroupCard == "" {
			reply.Nickname = sender
		}
		if reply.Content == "" {
			reply.Content = content
		}
	}
	return reply
}
