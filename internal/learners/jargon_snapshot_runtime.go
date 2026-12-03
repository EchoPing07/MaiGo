package learners

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"MaiGo/internal/services"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

type jargonInheritedRow struct {
	SnapshotID int64
	Chat       string
}

func readJargonSnapshotViewTx(tx *gorm.DB, virtualID int64) (*Jargon, error) {
	if virtualID >= 0 {
		return nil, nil
	}
	var inherited jargonInheritedRow
	err := tx.Raw(`SELECT source.id AS snapshot_id,member.chat FROM jargon_snapshot_members member
		JOIN jargons source ON source.id=?-member.shift AND source.scope_kind='snapshot' AND source.scope_id=member.snapshot
		WHERE member.end_id=(SELECT min(end_id) FROM jargon_snapshot_members WHERE end_id>=?)
		AND member.chat IS NOT NULL AND NOT EXISTS(SELECT 1 FROM jargons WHERE id=?)`, -virtualID, -virtualID, virtualID).
		Scan(&inherited).Error
	if err != nil || inherited.SnapshotID == 0 || inherited.Chat == "" {
		return nil, err
	}
	var row Jargon
	if err := tx.First(&row, inherited.SnapshotID).Error; err != nil {
		return nil, err
	}
	row.ID = virtualID
	row.ScopeKind = "chat"
	row.ScopeID = inherited.Chat
	row.Archived = false
	row.Revision = 0
	return &row, nil
}

func materializeJargonIDTx(tx *gorm.DB, virtualID int64) error {
	if virtualID >= 0 {
		return nil
	}
	var inherited jargonInheritedRow
	err := tx.Raw(`SELECT source.id AS snapshot_id,member.chat FROM jargon_snapshot_members member
		JOIN jargons source ON source.id=?-member.shift AND source.scope_kind='snapshot' AND source.scope_id=member.snapshot
        WHERE member.end_id=(SELECT min(end_id) FROM jargon_snapshot_members WHERE end_id>=?)
          AND member.chat IS NOT NULL`, -virtualID, -virtualID).Scan(&inherited).Error
	if err != nil || inherited.SnapshotID == 0 || inherited.Chat == "" {
		return err
	}
	var exists int64
	if err := tx.Raw("SELECT count(*) FROM jargons WHERE id=?", virtualID).Row().Scan(&exists); err != nil || exists > 0 {
		return err
	}
	if err := tx.Exec(`INSERT INTO jargons(id,content,meaning,session_id_dict,count,is_jargon,is_complete,is_global,
        last_inference_count,created_timestamp,updated_timestamp,created_by,allow_update,scope_kind,scope_id,
        baseline_id,archived,revision,contributing_chats)
        SELECT ?,content,meaning,session_id_dict,count,is_jargon,is_complete,FALSE,last_inference_count,
        created_timestamp,updated_timestamp,created_by,allow_update,'chat',?,baseline_id,FALSE,0,contributing_chats
        FROM jargons WHERE id=?`, virtualID, inherited.Chat, inherited.SnapshotID).Error; err != nil {
		return err
	}
	return copyJargonSnapshotEvidenceTx(tx, inherited.SnapshotID, virtualID)
}

func copyJargonSnapshotEvidenceTx(tx *gorm.DB, sourceID, targetID int64) error {
	return tx.Exec(`INSERT INTO jargon_evidence_links(jargon_id,record_id)
        SELECT ?,record_id FROM jargon_evidence_links WHERE jargon_id=?
        ON CONFLICT(jargon_id,record_id) DO NOTHING`, targetID, sourceID).Error
}

func MaterializeJargonIDsTx(tx *gorm.DB, ids []int64) error {
	for _, id := range uniqueSnapshotIDs(ids) {
		if err := materializeJargonIDTx(tx, id); err != nil {
			return err
		}
	}
	return nil
}

func MaterializeJargonScopeTx(tx *gorm.DB, kind, scopeID string) error {
	return materializeJargonScopeTx(tx, kind, scopeID)
}

func materializeJargonScopeTx(tx *gorm.DB, kind, scopeID string) error {
	chats := []string{}
	switch kind {
	case "chat":
		if strings.TrimSpace(scopeID) != "" {
			chats = append(chats, scopeID)
		}
	case "group":
		var err error
		chats, err = services.ResolveJargonGroupMembersTx(tx, scopeID)
		if err != nil {
			return err
		}
	case "global":
		if err := tx.Model(&JargonSnapshotMember{}).Where("chat IS NOT NULL").Distinct("chat").Pluck("chat", &chats).Error; err != nil {
			return err
		}
	}
	chats = uniqueSnapshotChats(chats)
	if len(chats) == 0 {
		return nil
	}
	var members []JargonSnapshotMember
	if err := tx.Where("chat IN ?", chats).Order("end_id").Find(&members).Error; err != nil {
		return err
	}
	virtualIDs := make([]int64, 0)
	for _, member := range members {
		var ids []int64
		if err := tx.Model(&Jargon{}).Where("scope_kind='snapshot' AND scope_id=?", member.Snapshot).
			Pluck("id", &ids).Error; err != nil {
			return err
		}
		for _, snapshotID := range ids {
			virtualID := -(member.Shift + snapshotID)
			var count int64
			if err := tx.Model(&Jargon{}).Where("id=?", virtualID).Count(&count).Error; err != nil {
				return err
			}
			if count == 0 {
				virtualIDs = append(virtualIDs, virtualID)
			}
		}
	}
	for _, id := range uniqueSnapshotIDs(virtualIDs) {
		if err := materializeJargonIDTx(tx, id); err != nil {
			return fmt.Errorf("物化黑话快照 %d 失败: %w", id, err)
		}
	}
	return nil
}

func updateMaterializedJargonTx(tx *gorm.DB, id int64, input JargonUpdateInput) error {
	var row Jargon
	if err := tx.First(&row, id).Error; err != nil {
		return ErrNotFound
	}
	if row.Archived {
		return ErrNotFound
	}
	if input.ExpectedRevision != nil && row.Revision != *input.ExpectedRevision {
		return ErrJargonRevisionConflict
	}
	if input.Content != nil && strings.TrimSpace(*input.Content) != row.Content {
		return ErrJargonContentImmutable
	}
	if input.HasSessionIDs || input.HasSessionID || (input.IsGlobal != nil && *input.IsGlobal != row.IsGlobal) {
		return ErrJargonScopeChangeRequired
	}
	if input.Meaning != nil || input.HasMeaning {
		row.Meaning = ""
		if input.Meaning != nil {
			row.Meaning = strings.TrimSpace(*input.Meaning)
		}
	}
	if input.IsJargon != nil || input.HasIsJargon {
		if input.IsJargon == nil {
			row.IsJargon = nil
		} else {
			value := *input.IsJargon
			row.IsJargon = &value
		}
	}
	if input.CreatedBy != nil {
		row.CreatedBy = *input.CreatedBy
		if input.AllowUpdate == nil {
			row.AllowUpdate = row.CreatedBy != JargonCreatedByManual
		}
	}
	if input.AllowUpdate != nil {
		row.AllowUpdate = *input.AllowUpdate
	}
	if row.ScopeKind == "global" && row.AllowUpdate {
		row.IsComplete = false
	}
	row.Revision++
	row.UpdatedTimestamp = time.Now()
	result := tx.Model(&Jargon{}).Where("id=? AND archived=FALSE AND revision=?", id, row.Revision-1).Updates(map[string]any{
		"meaning": row.Meaning, "is_jargon": row.IsJargon, "allow_update": row.AllowUpdate,
		"created_by": row.CreatedBy, "is_complete": row.IsComplete,
		"revision": row.Revision, "updated_timestamp": row.UpdatedTimestamp,
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrJargonRevisionConflict
	}
	return nil
}

func uniqueSnapshotChats(chats []string) []string {
	seen := make(map[string]struct{}, len(chats))
	result := make([]string, 0, len(chats))
	for _, chat := range chats {
		if chat = strings.TrimSpace(chat); chat != "" {
			if _, exists := seen[chat]; !exists {
				seen[chat] = struct{}{}
				result = append(result, chat)
			}
		}
	}
	sort.Strings(result)
	return result
}

func uniqueSnapshotIDs(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	result := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			result = append(result, id)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}

func jargonContributingChats(row Jargon) []string {
	if row.ContributingChats == nil {
		return []string{}
	}
	var chats []string
	if json.Unmarshal([]byte(*row.ContributingChats), &chats) != nil {
		return []string{}
	}
	return uniqueSnapshotChats(chats)
}

type jargonPendingEvent struct {
	ID         uint
	Content    string
	Evidence   *string
	RecordedAt *time.Time
}

func assignDeferredJargonLearningTx(tx *gorm.DB, chats []string) error {
	for _, chat := range uniqueSnapshotChats(chats) {
		groups, err := services.ResolveJargonMembershipGroupsTx(tx, chat)
		if err != nil {
			return err
		}
		if len(groups) > 1 {
			continue
		}
		var pending []jargonPendingEvent
		if err := tx.Table("jargon_learning_records AS event").
			Select("event.id,event.content,event.evidence,event.recorded_at").
			Joins("JOIN jargon_deferred_learning AS deferred ON deferred.record_id=event.id").
			Where("deferred.source_session_id=? AND deferred.needs_dispatch=TRUE", chat).
			Where("NOT EXISTS (SELECT 1 FROM jargon_evidence_links link JOIN jargons owner ON owner.id=link.jargon_id WHERE link.record_id=event.id AND owner.scope_kind!='global')").
			Order("event.id ASC").Scan(&pending).Error; err != nil {
			return err
		}
		grouped := make(map[string][]jargonPendingEvent)
		order := make([]string, 0)
		for _, event := range pending {
			key := strings.ToLower(strings.TrimSpace(event.Content))
			if _, exists := grouped[key]; !exists {
				order = append(order, key)
			}
			grouped[key] = append(grouped[key], event)
		}
		for _, key := range order {
			events := grouped[key]
			if err := materializeJargonScopeTx(tx, "chat", chat); err != nil {
				return err
			}
			kind, scopeID := "chat", chat
			if len(groups) == 1 {
				kind, scopeID = "group", groups[0]
			}
			var row Jargon
			err := tx.Where("scope_kind=? AND scope_id=? AND lower(trim(content))=lower(trim(?)) AND archived=FALSE", kind, scopeID, events[0].Content).First(&row).Error
			if err != nil && err != gorm.ErrRecordNotFound {
				return err
			}
			if err == gorm.ErrRecordNotFound {
				dict, encodeErr := encodeSessionCounts(map[string]int{})
				if encodeErr != nil {
					return encodeErr
				}
				row = Jargon{Content: events[0].Content, Meaning: "", SessionIDDict: dict, CreatedBy: JargonCreatedByAI,
					ScopeKind: kind, ScopeID: scopeID, AllowUpdate: true}
				if err := tx.Create(&row).Error; err != nil {
					return err
				}
			}
			counts, decodeErr := parseSessionCounts(row.SessionIDDict)
			if decodeErr != nil {
				return decodeErr
			}
			if counts == nil {
				counts = map[string]int{}
			}
			counts[chat] += len(events)
			row.SessionIDDict, err = encodeSessionCounts(counts)
			if err != nil {
				return err
			}
			row.Count += len(events)
			row.Revision++
			observed := time.Now()
			for _, event := range events {
				if event.RecordedAt != nil && event.RecordedAt.After(observed) {
					observed = *event.RecordedAt
				}
			}
			if row.UpdatedTimestamp.After(observed) {
				observed = row.UpdatedTimestamp
			}
			row.UpdatedTimestamp = observed
			if kind == "group" {
				row.ContributingChats = encodeContributingChats(append(parseContributingChats(row.ContributingChats), chat))
			}
			if err := tx.Model(&Jargon{}).Where("id=?", row.ID).Updates(map[string]any{
				"session_id_dict": row.SessionIDDict, "count": row.Count, "revision": row.Revision,
				"updated_timestamp": row.UpdatedTimestamp, "contributing_chats": row.ContributingChats,
			}).Error; err != nil {
				return err
			}
			for _, event := range events {
				if err := tx.Create(&JargonEvidenceLink{JargonID: row.ID, RecordID: event.ID}).Error; err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func AssignDeferredJargonLearningTx(tx *gorm.DB, chats []string) error {
	return assignDeferredJargonLearningTx(tx, chats)
}

func JargonInheritedSourceID(db *gorm.DB, versionID int64) (int64, bool) {
	if versionID >= 0 {
		return 0, false
	}
	var source struct{ ID int64 }
	err := db.Raw(`SELECT s.id FROM jargon_snapshot_members m JOIN jargons s
        ON s.id=?-m.shift AND s.scope_kind='snapshot' AND s.scope_id=m.snapshot
        WHERE m.end_id=(SELECT min(end_id) FROM jargon_snapshot_members WHERE end_id>=?)
        AND m.chat IS NOT NULL AND NOT EXISTS(SELECT 1 FROM jargons WHERE id=?)`,
		-versionID, -versionID, versionID).Scan(&source).Error
	if err != nil || source.ID == 0 {
		return 0, false
	}
	return source.ID, true
}

func attachCommonJargonLearningTx(tx *gorm.DB, event JargonLearningRecord) error {
	var common Jargon
	err := tx.Where("scope_kind='global' AND archived=FALSE AND lower(trim(content))=lower(trim(?))", event.Content).First(&common).Error
	if errorsIsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	common.Count++
	if event.SessionID != nil && strings.TrimSpace(*event.SessionID) != "" {
		chat := strings.TrimSpace(*event.SessionID)
		counts, decodeErr := parseSessionCounts(common.SessionIDDict)
		if decodeErr != nil {
			return decodeErr
		}
		if counts == nil {
			counts = map[string]int{}
		}
		counts[chat]++
		common.SessionIDDict, err = encodeSessionCounts(counts)
		if err != nil {
			return err
		}
	}
	observed := time.Now()
	if event.RecordedAt != nil {
		observed = *event.RecordedAt
	}
	if common.UpdatedTimestamp.After(observed) {
		observed = common.UpdatedTimestamp
	}
	common.UpdatedTimestamp = observed
	if err := tx.Save(&common).Error; err != nil {
		return err
	}
	return tx.Create(&JargonEvidenceLink{JargonID: common.ID, RecordID: event.ID}).Error
}

type jargonLearningEvent struct {
	ID       uint
	Excerpt  string
	Evidence *string
}

func (s *GORMStore) LoadJargonLearningMaterial(ctx context.Context, jargonID int64) ([]string, []JargonEvidenceGroup, error) {
	var row Jargon
	if err := s.db.WithContext(ctx).First(&row, jargonID).Error; err != nil {
		return nil, nil, err
	}
	recentLimit := 24
	if row.ScopeKind == "global" && row.Count-row.LastInferenceCount > recentLimit {
		recentLimit = row.Count - row.LastInferenceCount
	}
	sourceID := jargonID
	if jargonID < 0 {
		var inherited struct{ ID int64 }
		err := s.db.WithContext(ctx).Raw(`SELECT s.id FROM jargon_snapshot_members m JOIN jargons s
            ON s.id=?-m.shift AND s.scope_kind='snapshot' AND s.scope_id=m.snapshot
            WHERE m.end_id=(SELECT min(end_id) FROM jargon_snapshot_members WHERE end_id>=?)
            AND m.chat IS NOT NULL AND NOT EXISTS(SELECT 1 FROM jargons WHERE id=?)`,
			-jargonID, -jargonID, jargonID).Scan(&inherited).Error
		if err != nil {
			return nil, nil, err
		}
		if inherited.ID != 0 {
			sourceID = inherited.ID
		}
	}
	load := func(query *gorm.DB) ([]jargonLearningEvent, error) {
		var events []jargonLearningEvent
		err := query.Scan(&events).Error
		return events, err
	}
	recent, err := load(s.db.WithContext(ctx).Table("jargon_learning_records AS r").
		Select("r.id,r.excerpt,r.evidence").
		Joins("JOIN jargon_evidence_links AS l ON l.record_id=r.id").
		Where("l.jargon_id=?", sourceID).Order("r.id DESC").Limit(recentLimit))
	if err != nil {
		return nil, nil, err
	}
	first, err := load(s.db.WithContext(ctx).Table("jargon_learning_records AS r").
		Select("r.id,r.excerpt,r.evidence").
		Joins("JOIN jargon_evidence_links AS l ON l.record_id=r.id").
		Where("l.jargon_id=?", sourceID).Order("r.id ASC").Limit(8))
	if err != nil {
		return nil, nil, err
	}
	deferred, err := load(s.db.WithContext(ctx).Table("jargon_learning_records AS r").
		Select("r.id,r.excerpt,r.evidence").
		Joins("JOIN jargon_evidence_links AS l ON l.record_id=r.id").
		Joins("JOIN jargon_deferred_learning AS q ON q.record_id=r.id").
		Where("l.jargon_id=?", sourceID).Order("r.id DESC").Limit(8))
	if err != nil {
		return nil, nil, err
	}
	ordered := make([]jargonLearningEvent, 0, len(first)+len(deferred)+len(recent))
	seen := make(map[uint]struct{}, len(first)+len(deferred)+len(recent))
	appendEvents := func(events []jargonLearningEvent, reverse bool) {
		for index := range events {
			event := events[index]
			if reverse {
				event = events[len(events)-1-index]
			}
			if _, exists := seen[event.ID]; exists {
				continue
			}
			seen[event.ID] = struct{}{}
			ordered = append(ordered, event)
		}
	}
	appendEvents(first, false)
	appendEvents(deferred, true)
	appendEvents(recent, true)
	excerpts := make([]string, 0, len(ordered))
	refs := make([]JargonEvidenceGroup, 0)
	for _, event := range ordered {
		if strings.TrimSpace(event.Excerpt) != "" {
			excerpts = append(excerpts, event.Excerpt)
			continue
		}
		if event.Evidence != nil {
			refs = append(refs, ParseJargonEvidenceGroups(*event.Evidence)...)
		}
	}
	return excerpts, refs, nil
}

func deferredJargonChats(ctx context.Context, db *gorm.DB) ([]string, error) {
	var chats []string
	err := db.WithContext(ctx).Model(&JargonDeferredLearning{}).
		Where("needs_dispatch = ?", true).Distinct("source_session_id").Pluck("source_session_id", &chats).Error
	return chats, err
}

func prepareDeferredJargonInference(ctx context.Context, db *gorm.DB, chat string) ([]int64, error) {
	jobs := make([]int64, 0)
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		groups, err := services.ResolveJargonMembershipGroupsTx(tx, chat)
		if err != nil {
			return err
		}
		if len(groups) > 1 {
			return nil
		}
		if err := assignDeferredJargonLearningTx(tx, []string{chat}); err != nil {
			return err
		}
		var rows []struct {
			RecordID           uint
			JargonID           int64
			Archived           bool
			AllowUpdate        bool
			IsComplete         bool
			ScopeKind          string
			ScopeID            string
			Count              int
			LastInferenceCount int
		}
		if err := tx.Raw(`SELECT link.record_id,j.id jargon_id,j.archived,j.allow_update,j.is_complete,
            j.scope_kind,j.scope_id,j.count,j.last_inference_count
            FROM jargon_deferred_learning q
            JOIN jargon_evidence_links link ON link.record_id=q.record_id
            JOIN jargons j ON j.id=link.jargon_id
            WHERE q.source_session_id=? AND q.needs_dispatch=TRUE`, chat).Scan(&rows).Error; err != nil {
			return err
		}
		groupSet := make(map[string]struct{}, len(groups))
		for _, group := range groups {
			groupSet[group] = struct{}{}
		}
		ready := make(map[uint]struct{})
		inspected := make(map[uint]struct{})
		for _, row := range rows {
			inspected[row.RecordID] = struct{}{}
			rec := JargonRecord{ID: row.JargonID, AllowUpdate: row.AllowUpdate, IsComplete: row.IsComplete,
				ScopeKind: row.ScopeKind, ScopeID: row.ScopeID, Count: row.Count, LastInferenceCount: row.LastInferenceCount}
			if row.Archived || !ShouldInferRecord(&rec) {
				continue
			}
			_, inGroup := groupSet[row.ScopeID]
			if (row.ScopeKind == "chat" && row.ScopeID == chat) || (row.ScopeKind == "group" && inGroup) {
				jobs = append(jobs, row.JargonID)
				ready[row.RecordID] = struct{}{}
			}
		}
		waiting := make([]uint, 0)
		for recordID := range inspected {
			if _, ok := ready[recordID]; !ok {
				waiting = append(waiting, recordID)
			}
		}
		if len(waiting) > 0 {
			if err := tx.Model(&JargonDeferredLearning{}).Where("record_id IN ?", waiting).
				Update("needs_dispatch", false).Error; err != nil {
				return err
			}
		}
		sort.Slice(jobs, func(i, j int) bool { return jobs[i] < jobs[j] })
		return nil
	})
	return jobs, err
}

func finishDeferredJargonInferenceTx(tx *gorm.DB, jargonID int64) error {
	return tx.Exec(`DELETE FROM jargon_deferred_learning WHERE record_id IN
        (SELECT record_id FROM jargon_evidence_links WHERE jargon_id=?)`, jargonID).Error
}

func RunDeferredJargonReplay(ctx context.Context, db *gorm.DB) {
	replay := func() {
		if err := replayDeferredJargonLearning(ctx, db); err != nil {
			zap.L().Error("恢复暂存黑话线索失败", zap.Error(err))
		}
	}
	replay()
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			replay()
		}
	}
}

func replayDeferredJargonLearning(ctx context.Context, db *gorm.DB) error {
	chats, err := deferredJargonChats(ctx, db)
	if err != nil {
		return err
	}
	reg := DefaultRegistry()
	for _, chat := range chats {
		jobs, err := prepareDeferredJargonInference(ctx, db, chat)
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			continue
		}
		if _, learn := reg.ChatConfig().GetJargonConfig(chat); !learn {
			continue
		}
		sessionName := reg.LearningSessionDisplayName(ctx, chat)
		if sessionName == "" {
			sessionName = chat
		}
		miner := NewMiner(chat, sessionName, NewJargonService(reg))
		if router := reg.JargonRouter(); router != nil {
			miner.SetMeaningInferencer(&MeaningInferencer{Router: router})
		}
		for _, jargonID := range jobs {
			if err := miner.InferMeaningByID(ctx, jargonID); err != nil {
				zap.L().Error("处理暂存黑话线索失败",
					zap.String("session_id", chat), zap.Int64("jargon_id", jargonID), zap.Error(err))
			}
		}
	}
	return nil
}
