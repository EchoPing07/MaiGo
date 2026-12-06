package chat

import (
	"context"
	"sort"
	"strconv"
	"strings"

	"MaiGo/internal/chat/session"
	"MaiGo/internal/common/database"
	"MaiGo/internal/core/internal_chat"
	"MaiGo/internal/platform_io"
)

type SessionListResult struct {
	Items []chatSessionItem
	Total int
}

func ListChatSessions(ctx context.Context, mem *memory.Manager, limit, offset int) (SessionListResult, error) {
	items := make([]chatSessionItem, 0, limit+offset)
	for _, kind := range []string{memory.ConversationKindGroup, memory.ConversationKindPrivate} {
		rows, err := mem.ListConversationTargets(ctx, kind, false)
		if err != nil {
			return SessionListResult{}, err
		}
		for _, row := range rows {
			if kind == memory.ConversationKindPrivate && row.TargetID == internalchat.OwnerNumericID {
				continue
			}
			key := chatsession.ConversationKey(kind, row.TargetID)
			items = append(items, chatSessionItem{
				ConversationKey: key,
				Kind:            kind,
				TargetID:        row.TargetID,
				Name:            row.Name,
				Active:          row.Active,
				Blocked:         row.Blocked,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Active != items[j].Active {
			return items[i].Active
		}
		return items[i].ConversationKey < items[j].ConversationKey
	})
	total := len(items)
	if offset >= total {
		items = nil
	} else {
		end := offset + limit
		if end > total {
			end = total
		}
		items = items[offset:end]
	}
	if len(items) == 0 || mem.GetDB() == nil {
		return SessionListResult{Items: items, Total: total}, nil
	}

	groupIDs := make([]string, 0, len(items))
	privateIDs := make([]string, 0, len(items))
	for _, item := range items {
		targetStr := strconv.FormatInt(item.TargetID, 10)
		if item.Kind == memory.ConversationKindGroup {
			groupIDs = append(groupIDs, targetStr)
		} else {
			privateIDs = append(privateIDs, targetStr)
		}
	}
	groupIDs = uniqueNonEmptyStrings(groupIDs)
	privateIDs = uniqueNonEmptyStrings(privateIDs)

	db := mem.GetDB().WithContext(ctx)
	groupMatches := map[string]map[string]chatsession.Record{}
	for start := 0; start < len(groupIDs); start += chatSQLInChunkSize {
		end := start + chatSQLInChunkSize
		if end > len(groupIDs) {
			end = len(groupIDs)
		}
		var rows []chatsession.Record
		if err := db.Where("platform = ? AND group_id IN ?", platformio.PlatformQQ, groupIDs[start:end]).Find(&rows).Error; err != nil {
			continue
		}
		for _, rec := range rows {
			if strings.TrimSpace(rec.Platform) != platformio.PlatformQQ || !rec.IsGroup() || rec.GroupID == nil {
				continue
			}
			key := strings.TrimSpace(*rec.GroupID)
			if groupMatches[key] == nil {
				groupMatches[key] = map[string]chatsession.Record{}
			}
			groupMatches[key][rec.SessionID] = rec
		}
	}

	privateMatches := map[string]map[string]chatsession.Record{}
	for start := 0; start < len(privateIDs); start += chatSQLInChunkSize {
		end := start + chatSQLInChunkSize
		if end > len(privateIDs) {
			end = len(privateIDs)
		}
		var rows []chatsession.Record
		if err := db.Where("platform = ? AND user_id IN ? AND trim(coalesce(group_id, '')) = ''", platformio.PlatformQQ, privateIDs[start:end]).Find(&rows).Error; err != nil {
			continue
		}
		for _, rec := range rows {
			if strings.TrimSpace(rec.Platform) != platformio.PlatformQQ || rec.IsGroup() || rec.UserID == nil {
				continue
			}
			key := strings.TrimSpace(*rec.UserID)
			if privateMatches[key] == nil {
				privateMatches[key] = map[string]chatsession.Record{}
			}
			privateMatches[key][rec.SessionID] = rec
		}
	}

	for i := range items {
		targetStr := strconv.FormatInt(items[i].TargetID, 10)
		var matched map[string]chatsession.Record
		if items[i].Kind == memory.ConversationKindGroup {
			matched = groupMatches[targetStr]
		} else {
			matched = privateMatches[targetStr]
		}
		if len(matched) != 1 {
			continue
		}
		for _, rec := range matched {
			recCopy := rec
			items[i].SessionID = recCopy.SessionID
			if display := chatsession.DisplayName(&recCopy); display != "" {
				items[i].Name = display
			}
		}
	}
	return SessionListResult{Items: items, Total: total}, nil
}
