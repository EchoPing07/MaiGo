package services

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	memory "MaiGo/internal/common/database"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// syncJargonGroupScopeTx applies the v1.4.9 group membership transfer protocol.
// The caller owns the surrounding transaction and the sharing-group lock.
func syncJargonGroupScopeTx(tx *gorm.DB, groupID string, before, after []string, wasGlobal bool) error {
	beforeSet := stringSet(before)
	afterSet := stringSet(after)
	joined := difference(afterSet, beforeSet)
	left := difference(beforeSet, afterSet)
	if len(joined) == 0 && len(left) == 0 {
		return nil
	}

	destinations := make(map[string][]string)
	independent := make([]string, 0)
	for chat := range left {
		groups, err := storedJargonMembersTx(tx, chat)
		if err != nil {
			return err
		}
		if len(groups) == 1 {
			destinations[groups[0]] = append(destinations[groups[0]], chat)
		} else if len(groups) == 0 {
			independent = append(independent, chat)
		}
	}
	if len(joined) > 0 {
		for chat := range joined {
			destinations[groupID] = append(destinations[groupID], chat)
		}
	}
	for target := range destinations {
		sort.Strings(destinations[target])
	}
	sort.Strings(independent)
	if wasGlobal {
		if err := inheritContributedWordsTx(tx, groupID, independent); err != nil {
			return err
		}
	} else if len(independent) > 0 {
		if err := freezeGroupTx(tx, groupID, independent); err != nil {
			return err
		}
	}
	for target, chats := range destinations {
		if err := inheritScopeMembersTx(tx, target, chats); err != nil {
			return err
		}
	}
	if AssignDeferredJargonLearningTx != nil {
		affected := make([]string, 0, len(joined)+len(left))
		for chat := range joined {
			affected = append(affected, chat)
		}
		for chat := range left {
			affected = append(affected, chat)
		}
		if err := AssignDeferredJargonLearningTx(tx, affected); err != nil {
			return err
		}
	}
	return nil
}

var AssignDeferredJargonLearningTx func(tx *gorm.DB, chats []string) error

func jargonGlobalSourceChatsTx(tx *gorm.DB, group SharingGroupSnapshot) ([]string, error) {
	var rawChats []*string
	if err := tx.Model(&memory.Jargon{}).
		Where("archived=FALSE AND scope_kind='group' AND scope_id=?", group.ID).
		Pluck("contributing_chats", &rawChats).Error; err != nil {
		return nil, err
	}
	sources := make([]string, 0)
	for _, raw := range rawChats {
		if raw == nil {
			continue
		}
		var chats []string
		if json.Unmarshal([]byte(*raw), &chats) != nil {
			continue
		}
		sources = append(sources, chats...)
	}
	var deferred []string
	if err := tx.Model(&memory.JargonDeferredLearning{}).
		Distinct("source_session_id").Pluck("source_session_id", &deferred).Error; err != nil {
		return nil, err
	}
	sources = append(sources, deferred...)
	return uniqueStrings(sources), nil
}

func stringSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			result[value] = struct{}{}
		}
	}
	return result
}

func difference(left, right map[string]struct{}) map[string]struct{} {
	result := make(map[string]struct{})
	for value := range left {
		if _, exists := right[value]; !exists {
			result[value] = struct{}{}
		}
	}
	return result
}

func storedJargonMembersTx(tx *gorm.DB, chat string) ([]string, error) {
	query := `WITH active AS (
        SELECT g.id FROM sharing_groups g JOIN sharing_group_capabilities c ON c.group_id=g.id
        WHERE g.enabled=TRUE AND c.capability='jargon' AND c.enabled=TRUE
    ), members AS (
        SELECT m.group_id,m.session_id FROM sharing_group_members m JOIN active a ON a.id=m.group_id
        UNION SELECT r.group_id,c.session_id FROM sharing_group_rules r JOIN active a ON a.id=r.group_id
        JOIN chat_sessions c ON (r.platform='*' OR r.platform=c.platform)
          AND (r.rule_type='all' OR r.rule_type=CASE WHEN coalesce(c.group_id,'')!='' THEN 'group' ELSE 'private' END)
          AND (r.item_id='*' OR r.item_id=coalesce(nullif(c.group_id,''),c.user_id))
        UNION SELECT r.group_id,h.scope_id FROM sharing_group_rules r JOIN active a ON a.id=r.group_id
        CROSS JOIN (SELECT DISTINCT scope_id FROM jargons WHERE scope_kind='chat' AND archived=FALSE) h
        WHERE r.platform='*' AND r.item_id='*' AND r.rule_type='all'
    ) SELECT DISTINCT group_id FROM members WHERE session_id = ? ORDER BY group_id`
	var groups []string
	if err := tx.Raw(query, chat).Scan(&groups).Error; err != nil {
		return nil, fmt.Errorf("读取黑话相通组成员失败: %w", err)
	}
	return groups, nil
}

func ResolveJargonMembershipGroupsTx(tx *gorm.DB, chat string) ([]string, error) {
	return storedJargonMembersTx(tx, chat)
}

func groupResolvedMembersTx(tx *gorm.DB, groupID string) ([]string, error) {
	query := `SELECT session_id FROM sharing_group_members WHERE group_id=?
        UNION SELECT c.session_id FROM sharing_group_rules r JOIN chat_sessions c ON r.group_id=?
        AND (r.platform='*' OR r.platform=c.platform)
        AND (r.rule_type='all' OR r.rule_type=CASE WHEN coalesce(c.group_id,'')!='' THEN 'group' ELSE 'private' END)
        AND (r.item_id='*' OR r.item_id=coalesce(nullif(c.group_id,''),c.user_id))
        UNION SELECT h.scope_id FROM sharing_group_rules r
        CROSS JOIN (SELECT DISTINCT scope_id FROM jargons WHERE scope_kind='chat' AND archived=FALSE) h
        WHERE r.group_id=? AND r.platform='*' AND r.item_id='*' AND r.rule_type='all'`
	var members []string
	if err := tx.Raw(query, groupID, groupID, groupID).Scan(&members).Error; err != nil {
		return nil, fmt.Errorf("读取黑话共享组目标失败: %w", err)
	}
	return uniqueStrings(members), nil
}

func ResolveJargonGroupMembersTx(tx *gorm.DB, groupID string) ([]string, error) {
	return groupResolvedMembersTx(tx, groupID)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			if _, exists := seen[value]; !exists {
				seen[value] = struct{}{}
				result = append(result, value)
			}
		}
	}
	sort.Strings(result)
	return result
}

const jargonScopeColumns = `content,meaning,session_id_dict,count,is_jargon,is_complete,is_global,last_inference_count,created_timestamp,updated_timestamp,created_by,allow_update,scope_kind,scope_id,baseline_id,archived,revision,contributing_chats`

func freezeGroupTx(tx *gorm.DB, groupID string, chats []string) error {
	if len(chats) == 0 {
		return nil
	}
	snapshot := uuid.NewString()
	if err := tx.Exec(`INSERT INTO jargons (`+jargonScopeColumns+`)
        SELECT content,meaning,session_id_dict,count,is_jargon,is_complete,FALSE,last_inference_count,
        created_timestamp,updated_timestamp,created_by,allow_update,'snapshot',?,coalesce(baseline_id,id),TRUE,0,contributing_chats
        FROM jargons WHERE archived=FALSE AND scope_kind='group' AND scope_id=?`, snapshot, groupID).Error; err != nil {
		return err
	}
	var first, last int64
	if err := tx.Raw("SELECT coalesce(min(id),0),coalesce(max(id),0) FROM jargons WHERE scope_kind='snapshot' AND scope_id=?", snapshot).Row().Scan(&first, &last); err != nil || first == 0 {
		return err
	}
	if err := tx.Exec(`INSERT INTO jargon_evidence_links(jargon_id,record_id)
        SELECT f.id,e.record_id FROM jargons s JOIN jargon_evidence_links e ON e.jargon_id=s.id
        JOIN jargons f ON f.scope_kind='snapshot' AND f.scope_id=? AND lower(trim(f.content))=lower(trim(s.content))
        WHERE s.scope_kind='group' AND s.scope_id=? AND s.archived=FALSE`, snapshot, groupID).Error; err != nil {
		return err
	}
	var end int64
	if err := tx.Raw("SELECT coalesce(max(end_id),0) FROM jargon_snapshot_members").Row().Scan(&end); err != nil {
		return err
	}
	width := last - first + 1
	for index, chat := range chats {
		endID := end + int64(index+1)*width
		shift := endID - last
		if err := tx.Exec("INSERT INTO jargon_snapshot_members(end_id,shift,snapshot,chat) VALUES(?,?,?,?)", endID, shift, snapshot, chat).Error; err != nil {
			return err
		}
	}
	var collisions []struct {
		ID        int64
		VirtualID int64
	}
	if err := tx.Raw(`SELECT c.id,-(m.shift+f.id) FROM jargon_snapshot_members m
        JOIN jargons c ON c.scope_kind='chat' AND c.scope_id=m.chat AND c.archived=FALSE
        JOIN jargons f ON f.scope_kind='snapshot' AND f.scope_id=m.snapshot AND lower(trim(f.content))=lower(trim(c.content))
        WHERE m.snapshot=?`, snapshot).Scan(&collisions).Error; err != nil {
		return err
	}
	for _, collision := range collisions {
		if err := tx.Exec("UPDATE jargons SET archived=TRUE,revision=revision+1 WHERE id=?", collision.ID).Error; err != nil {
			return err
		}
		if err := materializeJargonIDTx(tx, collision.VirtualID); err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO jargon_evidence_links(jargon_id,record_id)
            SELECT ?,record_id FROM jargon_evidence_links WHERE jargon_id=? ON CONFLICT(jargon_id,record_id) DO NOTHING`, collision.VirtualID, collision.ID).Error; err != nil {
			return err
		}
	}
	return nil
}

func inheritContributedWordsTx(tx *gorm.DB, groupID string, chats []string) error {
	for _, chat := range chats {
		var rows []memory.Jargon
		if err := tx.Where("scope_kind='group' AND scope_id=? AND archived=FALSE", groupID).Find(&rows).Error; err != nil {
			return err
		}
		for _, source := range rows {
			owners := parseJargonOwners(source.ContributingChats)
			if _, exists := owners[chat]; !exists {
				continue
			}
			var existing memory.Jargon
			err := tx.Where("scope_kind='chat' AND scope_id=? AND archived=FALSE AND lower(trim(content))=lower(trim(?))", chat, source.Content).First(&existing).Error
			if err == nil {
				if err := copyJargonEvidenceTx(tx, source.ID, existing.ID); err != nil {
					return err
				}
				continue
			}
			if err != nil && err != gorm.ErrRecordNotFound {
				return err
			}
			clone := source
			clone.ID = 0
			clone.ScopeKind = "chat"
			clone.ScopeID = chat
			clone.Archived = false
			clone.Revision = 0
			clone.IsGlobal = false
			if err := tx.Create(&clone).Error; err != nil {
				return err
			}
			if err := copyJargonEvidenceTx(tx, source.ID, clone.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func inheritScopeMembersTx(tx *gorm.DB, groupID string, chats []string) error {
	if len(chats) == 0 {
		return nil
	}
	if err := tx.Exec("CREATE TEMP TABLE jargon_scope_sources(id BIGINT NOT NULL, term TEXT NOT NULL)").Error; err != nil {
		return err
	}
	defer tx.Exec("DROP TABLE jargon_scope_sources")
	if err := tx.Exec(`INSERT INTO jargon_scope_sources
        SELECT id,lower(trim(content)) FROM jargons WHERE archived=FALSE AND scope_kind='chat' AND scope_id IN ?`, chats).Error; err != nil {
		return err
	}
	if err := tx.Exec(`INSERT INTO jargon_scope_sources
        SELECT id,lower(trim(content)) FROM jargons WHERE archived=FALSE AND scope_kind='group' AND scope_id=?`, groupID).Error; err != nil {
		return err
	}
	if err := tx.Exec(`INSERT INTO jargon_scope_sources
        SELECT s.id,lower(trim(s.content)) FROM jargons s JOIN jargon_snapshot_members m ON m.snapshot=s.scope_id
        WHERE s.scope_kind='snapshot' AND m.chat IN ? AND NOT EXISTS(SELECT 1 FROM jargons WHERE id=-(m.shift+s.id))`, chats).Error; err != nil {
		return err
	}
	if err := tx.Exec(`CREATE TEMP TABLE jargon_scope_winners AS SELECT id,term,scope_kind FROM (
        SELECT j.id,s.term,j.scope_kind,row_number() OVER (PARTITION BY s.term ORDER BY
        (j.allow_update=FALSE) DESC,(j.is_jargon IS TRUE AND trim(j.meaning)!='') DESC,
        (j.is_jargon IS NOT NULL) DESC,(j.scope_kind='group') DESC,j.count DESC,j.id DESC) AS rank
        FROM jargon_scope_sources s JOIN jargons j ON j.id=s.id) ranked WHERE rank=1`).Error; err != nil {
		return err
	}
	defer tx.Exec("DROP TABLE jargon_scope_winners")
	if err := tx.Exec(`UPDATE jargons SET archived=TRUE,revision=revision+1 WHERE id IN (SELECT id FROM jargon_scope_sources)
        AND scope_kind!='snapshot' AND id NOT IN (SELECT id FROM jargon_scope_winners WHERE scope_kind='group')`).Error; err != nil {
		return err
	}
	if err := tx.Exec(`INSERT INTO jargons (`+jargonScopeColumns+`)
        SELECT j.content,j.meaning,j.session_id_dict,j.count,j.is_jargon,j.is_complete,FALSE,j.last_inference_count,
        j.created_timestamp,j.updated_timestamp,j.created_by,j.allow_update,'group',?,coalesce(j.baseline_id,j.id),FALSE,0,j.contributing_chats
        FROM jargon_scope_winners w JOIN jargons j ON j.id=w.id WHERE w.scope_kind!='group'`, groupID).Error; err != nil {
		return err
	}
	if err := tx.Exec(`INSERT INTO jargon_evidence_links(jargon_id,record_id)
        SELECT g.id,e.record_id FROM jargon_scope_sources s JOIN jargons g ON g.scope_kind='group' AND g.scope_id=?
        AND g.archived=FALSE AND lower(trim(g.content))=s.term JOIN jargon_evidence_links e ON e.jargon_id=s.id
        ON CONFLICT(jargon_id,record_id) DO NOTHING`, groupID).Error; err != nil {
		return err
	}
	if err := updateGroupContributingChatsTx(tx, groupID, chats); err != nil {
		return err
	}
	if err := tx.Exec(`UPDATE jargons SET revision=revision+1 WHERE scope_kind='group' AND scope_id=? AND archived=FALSE`, groupID).Error; err != nil {
		return err
	}
	for _, chat := range chats {
		if err := detachJargonSnapshotChatTx(tx, chat); err != nil {
			return err
		}
	}
	return nil
}

func updateGroupContributingChatsTx(tx *gorm.DB, groupID string, chats []string) error {
	var sources []struct {
		Term              string
		ScopeKind         string
		ScopeID           string
		ContributingChats *string
	}
	if err := tx.Raw(`SELECT s.term,j.scope_kind,j.scope_id,j.contributing_chats
        FROM jargon_scope_sources s JOIN jargons j ON j.id=s.id`).Scan(&sources).Error; err != nil {
		return err
	}
	owners := make(map[string]map[string]struct{})
	for _, source := range sources {
		switch source.ScopeKind {
		case "chat":
			addJargonOwner(owners, source.Term, source.ScopeID)
		case "group":
			for chat := range parseJargonOwners(source.ContributingChats) {
				addJargonOwner(owners, source.Term, chat)
			}
		case "snapshot":
			var members []string
			if err := tx.Raw(`SELECT chat FROM jargon_snapshot_members
                WHERE snapshot=? AND chat IS NOT NULL AND chat IN ?`, source.ScopeID, chats).Scan(&members).Error; err != nil {
				return err
			}
			allowed := stringSet(members)
			for chat := range parseJargonOwners(source.ContributingChats) {
				if _, ok := allowed[chat]; ok {
					addJargonOwner(owners, source.Term, chat)
				}
			}
		}
	}
	for term, chatSet := range owners {
		chats := make([]string, 0, len(chatSet))
		for chat := range chatSet {
			chats = append(chats, chat)
		}
		sort.Strings(chats)
		raw, err := json.Marshal(chats)
		if err != nil {
			return err
		}
		encoded := string(raw)
		if err := tx.Exec(`UPDATE jargons SET contributing_chats=?
            WHERE archived=FALSE AND scope_kind='group' AND scope_id=? AND lower(trim(content))=?`,
			encoded, groupID, term).Error; err != nil {
			return err
		}
	}
	return nil
}

func addJargonOwner(owners map[string]map[string]struct{}, term, chat string) {
	if strings.TrimSpace(term) == "" || strings.TrimSpace(chat) == "" {
		return
	}
	if owners[term] == nil {
		owners[term] = make(map[string]struct{})
	}
	owners[term][chat] = struct{}{}
}

func detachJargonSnapshotChatTx(tx *gorm.DB, chat string) error {
	var snapshots []string
	if err := tx.Raw("SELECT DISTINCT snapshot FROM jargon_snapshot_members WHERE chat=?", chat).Scan(&snapshots).Error; err != nil {
		return err
	}
	if err := tx.Exec("UPDATE jargon_snapshot_members SET chat=NULL WHERE chat=?", chat).Error; err != nil {
		return err
	}
	for _, snapshot := range snapshots {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM jargon_snapshot_members WHERE snapshot=? AND chat IS NOT NULL", snapshot).Row().Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if err := tx.Exec("DELETE FROM jargon_evidence_links WHERE jargon_id IN (SELECT id FROM jargons WHERE scope_kind='snapshot' AND scope_id=?)", snapshot).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM jargons WHERE scope_kind='snapshot' AND scope_id=?", snapshot).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func materializeJargonIDTx(tx *gorm.DB, virtualID int64) error {
	if virtualID >= 0 {
		return nil
	}
	var row struct {
		SnapshotID int64
		Chat       string
	}
	err := tx.Raw(`SELECT s.id AS snapshot_id,m.chat FROM jargon_snapshot_members m JOIN jargons s
        ON s.id=?-m.shift AND s.scope_kind='snapshot' AND s.scope_id=m.snapshot
        WHERE m.end_id=(SELECT min(end_id) FROM jargon_snapshot_members WHERE end_id>=?) AND m.chat IS NOT NULL
        AND NOT EXISTS(SELECT 1 FROM jargons WHERE id=?)`, -virtualID, -virtualID, virtualID).Scan(&row).Error
	if err != nil || row.SnapshotID == 0 || row.Chat == "" {
		return err
	}
	var exists int64
	if err := tx.Raw("SELECT count(*) FROM jargons WHERE id=?", virtualID).Row().Scan(&exists); err != nil || exists > 0 {
		return err
	}
	if err := tx.Exec(`INSERT INTO jargons(id,`+jargonScopeColumns+`)
        SELECT ?,s.content,s.meaning,s.session_id_dict,s.count,s.is_jargon,s.is_complete,FALSE,s.last_inference_count,
        s.created_timestamp,s.updated_timestamp,s.created_by,s.allow_update,'chat',?,s.baseline_id,FALSE,0,s.contributing_chats
        FROM jargons s WHERE s.id=?`, virtualID, row.Chat, row.SnapshotID).Error; err != nil {
		return err
	}
	return copyJargonEvidenceTx(tx, row.SnapshotID, virtualID)
}

func copyJargonEvidenceTx(tx *gorm.DB, source, target int64) error {
	return tx.Exec(`INSERT INTO jargon_evidence_links(jargon_id,record_id)
        SELECT ?,record_id FROM jargon_evidence_links WHERE jargon_id=? ON CONFLICT(jargon_id,record_id) DO NOTHING`, target, source).Error
}

func parseJargonOwners(raw *string) map[string]struct{} {
	owners := map[string]struct{}{}
	if raw == nil {
		return owners
	}
	var values []string
	if json.Unmarshal([]byte(*raw), &values) == nil {
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				owners[value] = struct{}{}
			}
		}
	}
	return owners
}
