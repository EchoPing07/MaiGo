package runtime

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	memruntime "MaiGo/internal/A_memorix/core/runtime"

	"MaiGo/internal/common/database"
	"MaiGo/internal/llm_models"
	"MaiGo/internal/person_info"
	"MaiGo/internal/platform_io/drivers/onebot"
	botservices "MaiGo/internal/services"

	"MaiGo/internal/platform_io"
	"go.uber.org/zap"
)

// SetSentMessageHandler 注入发送成功后的记忆自动化通知端口
func (a *Agent) SetSentMessageHandler(handler func(context.Context, *onebot.ConversationMessage) error) {
	if a == nil {
		return
	}
	a.setCallbacks(func(c *AgentCallbacks) { c.SentMessageHandler = handler })
}

// notifySentMessage 在成功发送后同步通知记忆自动化，入队失败只记录真实错误
func (a *Agent) notifySentMessage(ctx context.Context, msg *onebot.ConversationMessage) {
	if a == nil || msg == nil {
		return
	}
	notifyCtx := context.WithoutCancel(ctx)
	// 出站消息不带会话号；摘要写回按 MaiBot session_id 统计消息，缺号会被静默跳过
	if msg.SessionID == "" {
		msg.SessionID = a.resolveMaiBotSessionID(notifyCtx, msg.ConversationKind, msg.TargetID)
	}
	a.callbacksMu.RLock()
	handler := a.callbacks.SentMessageHandler
	a.callbacksMu.RUnlock()
	if handler == nil {
		return
	}
	if err := handler(notifyCtx, msg); err != nil {
		zap.L().Warn("发送后记忆自动化失败", zap.Error(err))
	}
}

// HandleSentPersonFact 处理一条已成功发送的机器人消息，提取人物事实并入写回队列
// 由记忆自动化协调器在发送成功后调用，统一处理人物事实写回
func (a *Agent) HandleSentPersonFact(ctx context.Context, botMsg *onebot.ConversationMessage) error {
	if a == nil || botMsg == nil || a.memory == nil {
		return nil
	}
	if !a.personFactWritebackEnabled() || memruntime.GetRuntimeKernel() == nil {
		return nil
	}
	ex := personinfo.DefaultRegistry().FactExtractorFromRegistry()
	if ex == nil {
		return nil
	}
	replyText := strings.TrimSpace(botMsg.FinalContent)
	if replyText == "" {
		replyText = strings.TrimSpace(botMsg.Content)
	}
	if personinfo.LooksEphemeralReply(replyText) {
		return nil
	}
	return a.runPersonFactWriteback(ctx, botMsg, replyText, ex)
}

func (a *Agent) runPersonFactWriteback(ctx context.Context, botMsg *onebot.ConversationMessage, replyText string, ex *personinfo.FactExtractor) error {
	sessionID := strings.TrimSpace(botMsg.SessionID)
	if sessionID == "" {
		sessionID = a.resolveMaiBotSessionID(ctx, botMsg.ConversationKind, botMsg.TargetID)
	}
	if sessionID == "" {
		return nil
	}
	target, evidence, err := a.collectPersonFactEvidence(ctx, botMsg, sessionID)
	if err != nil || target == nil || len(evidence.TargetMessages) == 0 {
		return err
	}
	personName := firstNonEmptyString(target.Profile.PersonName, target.Profile.Nickname, target.PersonID)
	ctx = llm.WithModelUsageMetadata(ctx, string(llm.TaskUtils), "A_Memorix.person_fact_writeback", sessionID)
	facts, err := ex.ExtractFactsFromReply(ctx, sessionID, target.PersonID, personName, replyText, formatPersonFactEvidence(evidence))
	if err != nil || len(facts) == 0 {
		return err
	}

	evidenceIDs := make([]string, 0, len(evidence.TargetMessages))
	for _, log := range evidence.TargetMessages {
		if id := personFactMessageID(log); id != "" {
			evidenceIDs = append(evidenceIDs, id)
		}
	}

	groupID := ""
	if botMsg.ConversationKind == memory.ConversationKindGroup {
		groupID = firstNonEmptyString(botMsg.ExternalTargetID, strconv.FormatInt(botMsg.TargetID, 10))
	}
	writebackErrs := make([]error, 0, len(facts))
	for _, fact := range facts {
		if strings.TrimSpace(fact.Fact) == "" {
			continue
		}
		if err := personinfo.EnqueueMemoryWriteback(ctx, personinfo.AnswerWritebackInput{
			PersonName:         personName,
			MemoryContent:      fact.Fact,
			ChatID:             sessionID,
			PersonID:           target.PersonID,
			Platform:           target.Platform,
			UserID:             target.UserID,
			GroupID:            groupID,
			EvidenceSource:     "user_supported",
			EvidenceMessageIDs: evidenceIDs,
			// fact_claim 只放三个固定键，对齐 Python memory_flow_service.py:184-192：
			// 语义判断由提取模型完成，来源 ID 由本次实际输入的消息确定，
			// 不能把模型生成的消息 ID / 引用当作真实证据写库。
			FactClaim: map[string]any{
				"authority":       "direct_user",
				"stability":       "stable",
				"profile_section": "stable_facts",
			},
		}); err != nil {
			writebackErrs = append(writebackErrs, err)
		}
	}
	return errors.Join(writebackErrs...)
}

type personFactTarget struct {
	PersonID string
	UserID   string
	Platform string
	Profile  *personinfo.Profile
}

type personFactEvidence struct {
	TargetMessages  []memory.MessageLog
	ContextMessages []memory.MessageLog
}

func (a *Agent) collectPersonFactEvidence(ctx context.Context, botMsg *onebot.ConversationMessage, sessionID string) (*personFactTarget, personFactEvidence, error) {
	var evidence personFactEvidence
	reg := personinfo.DefaultRegistry()
	platform := firstNonEmptyString(botMsg.Platform, a.conversationPlatform(botMsg.ConversationKind, botMsg.TargetID), platformio.PlatformQQ)
	targetFor := func(platform, userID string) *personFactTarget {
		if userID == "" || reg.IsBotSelf(platform, userID) {
			return nil
		}
		personID := reg.ResolvePersonID(ctx, platform, userID, "", true)
		if personID == "" {
			return nil
		}
		profile, err := reg.GetProfile(ctx, personID)
		if err != nil || profile == nil {
			return nil
		}
		return &personFactTarget{PersonID: personID, UserID: userID, Platform: platform, Profile: profile}
	}
	targetFromLog := func(log memory.MessageLog) *personFactTarget {
		if log.UserID == a.SelfID() {
			return nil
		}
		return targetFor(firstNonEmptyString(log.Platform, platform), personFactUserID(log))
	}

	messages := botservices.NewMessageService(a.memory.GetDB(), a.SelfID(), "")
	var target *personFactTarget
	if botMsg.ConversationKind == memory.ConversationKindPrivate {
		userID := botMsg.ExternalTargetID
		if userID == "" {
			record, err := a.chatSessions.GetExistingBySessionID(ctx, sessionID)
			if err != nil {
				return nil, evidence, err
			}
			if record != nil {
				userID = record.TargetID()
			}
		}
		target = targetFor(platform, firstNonEmptyString(userID, strconv.FormatInt(botMsg.TargetID, 10)))
		if target == nil {
			return nil, evidence, nil
		}
	}

	before := botMsg.Time
	if before.IsZero() {
		before = time.Now()
	}
	if botMsg.Reply != nil {
		replyID := botMsg.Reply.ExternalMessageID
		if replyID == "" && botMsg.Reply.MessageID != 0 {
			replyID = strconv.FormatInt(botMsg.Reply.MessageID, 10)
		}
		if replyID != "" {
			log, err := messages.GetMessageByID(ctx, replyID, sessionID)
			if err != nil {
				return nil, evidence, err
			}
			if log != nil && log.Timestamp.Before(before) {
				replyTarget := targetFromLog(*log)
				if target == nil {
					target = replyTarget
				}
				if replyTarget != nil && target.PersonID == replyTarget.PersonID && personFactMessageText(*log) != "" {
					evidence.TargetMessages = []memory.MessageLog{*log}
					evidence.ContextMessages, err = messages.GetMessagesBeforeTimeInChat(ctx, sessionID, before, 8, false)
					return target, evidence, err
				}
			}
		}
	}

	candidates, err := messages.GetMessagesBeforeTimeInChat(ctx, sessionID, before, 6, true)
	if err != nil {
		return nil, evidence, err
	}
	for i := len(candidates) - 1; i >= 0 && target == nil; i-- {
		target = targetFromLog(candidates[i])
	}
	if target == nil {
		return nil, evidence, nil
	}
	evidence.ContextMessages = candidates
	seen := make(map[string]struct{}, 3)
	for i := len(candidates) - 1; i >= 0 && len(evidence.TargetMessages) < 3; i-- {
		log := candidates[i]
		text := personFactMessageText(log)
		logPlatform, logUserID := firstNonEmptyString(log.Platform, platform), personFactUserID(log)
		if text == "" || logUserID == "" || reg.IsBotSelf(logPlatform, logUserID) ||
			reg.ResolvePersonID(ctx, logPlatform, logUserID, "", false) != target.PersonID {
			continue
		}
		key := firstNonEmptyString(personFactMessageID(log), logPlatform+":"+logUserID+":"+text)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		evidence.TargetMessages = append(evidence.TargetMessages, log)
	}
	slices.Reverse(evidence.TargetMessages)
	return target, evidence, nil
}

func personFactUserID(log memory.MessageLog) string {
	if id := strings.TrimSpace(log.ExternalUserID); id != "" {
		return id
	}
	if log.UserID == 0 {
		return ""
	}
	return strconv.FormatInt(log.UserID, 10)
}

func personFactMessageID(log memory.MessageLog) string {
	if id := strings.TrimSpace(log.ExternalMessageID); id != "" {
		return id
	}
	if log.MessageID == 0 {
		return ""
	}
	return strconv.FormatInt(log.MessageID, 10)
}

func personFactMessageText(log memory.MessageLog) string {
	text := strings.TrimSpace(log.ProcessedPlainText)
	if text == memory.RecalledMessageProcessedPlainText {
		return ""
	}
	return text
}

func formatPersonFactEvidence(evidence personFactEvidence) string {
	targetLines := make([]string, 0, len(evidence.TargetMessages))
	targetReferences := make(map[uint]string, len(evidence.TargetMessages))
	for index, log := range evidence.TargetMessages {
		text := personFactMessageText(log)
		if id := personFactMessageID(log); id != "" {
			targetLines = append(targetLines, "- [消息ID: "+id+"] "+text)
			targetReferences[log.ID] = id
		} else {
			targetLines = append(targetLines, "- "+text)
			targetReferences[log.ID] = "第" + strconv.Itoa(index+1) + "条"
		}
	}

	contextLines := make([]string, 0, len(evidence.ContextMessages))
	for _, log := range evidence.ContextMessages {
		if reference := targetReferences[log.ID]; reference != "" {
			contextLines = append(contextLines, "- [目标用户发言，正文见目标证据 "+reference+"]")
			continue
		}
		text := personFactMessageText(log)
		if text == "" {
			continue
		}
		if sender := firstNonEmptyString(log.UserCardname, log.UserNickname, personFactUserID(log)); sender != "" {
			text = sender + ": " + text
		}
		contextLines = append(contextLines, "- "+text)
	}

	text := "目标用户原始发言（事实值必须来自这里）：\n" + strings.Join(targetLines, "\n")
	if len(contextLines) > 0 {
		text += "\n\n邻近上下文（只用于理解省略、追问和指代，不能单独作为事实来源）：\n" + strings.Join(contextLines, "\n")
	}
	return text
}
