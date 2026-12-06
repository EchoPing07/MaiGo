package personinfo

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm"
)

// GetPersonRecord 按 person_id 读取原始记录，对齐 WebUI 人物详情
func (r *Registry) GetPersonRecord(ctx context.Context, personID string) (*PersonInfo, error) {
	rec, err := r.loadPersonByID(ctx, personID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrPersonNotFound
		}
		if errors.Is(err, errMemoryUnavailable) {
			return nil, ErrMemoryUnavailable
		}
		return nil, err
	}
	return rec, nil
}

// DeletePerson 删除指定 person_id，返回被删除记录的展示名
func (r *Registry) DeletePerson(ctx context.Context, personID string) (string, error) {
	rec, err := r.GetPersonRecord(ctx, personID)
	if err != nil {
		return "", err
	}
	display := strings.TrimSpace(individualDisplayName(rec))
	if display == "" {
		display = strings.TrimSpace(rec.UserNickname)
	}
	if display == "" {
		display = rec.UserID
	}
	if err := r.db(ctx).Where("person_id = ?", personID).Delete(&PersonInfo{}).Error; err != nil {
		return "", err
	}
	return display, nil
}

// PersonStats 人物统计：总数、已认识、未知与平台分布
func (r *Registry) PersonStats(ctx context.Context) (total, known, individuals, linked int, platforms map[string]int, err error) {
	db := r.db(ctx)
	if db == nil {
		return 0, 0, 0, 0, nil, ErrMemoryUnavailable
	}
	if !hasPersonInfoTable(db) {
		return 0, 0, 0, 0, map[string]int{}, nil
	}
	var totals []struct {
		IsKnown bool
		Total   int
	}
	if err := db.WithContext(ctx).Table("person_info").
		Select("individuals.is_known AS is_known, COUNT(person_info.id) AS total").
		Joins("JOIN individuals ON individuals.individual_id = person_info.individual_id").
		Group("individuals.is_known").Scan(&totals).Error; err != nil {
		return 0, 0, 0, 0, nil, err
	}
	platforms = map[string]int{}
	for _, row := range totals {
		total += row.Total
		if row.IsKnown {
			known += row.Total
		}
	}
	var platformRows []struct {
		Platform string
		Total    int
	}
	if err := db.WithContext(ctx).Model(&PersonInfo{}).
		Select("platform, COUNT(*) AS total").Group("platform").Scan(&platformRows).Error; err != nil {
		return 0, 0, 0, 0, nil, err
	}
	for _, row := range platformRows {
		if strings.TrimSpace(row.Platform) == "" {
			continue
		}
		platforms[row.Platform] = row.Total
	}
	var individualCount, linkedCount int64
	if err := db.WithContext(ctx).Model(&PersonInfo{}).Distinct("individual_id").Count(&individualCount).Error; err != nil {
		return 0, 0, 0, 0, nil, err
	}
	linkedRows := db.WithContext(ctx).Model(&PersonInfo{}).Select("individual_id").Group("individual_id").Having("COUNT(*) > 1")
	if err := db.WithContext(ctx).Table("(?) AS linked_individuals", linkedRows).Count(&linkedCount).Error; err != nil {
		return 0, 0, 0, 0, nil, err
	}
	return total, known, int(individualCount), int(linkedCount), platforms, nil
}

// BatchDeletePersons 批量删除，缺失的 ID 计入失败列表
func (r *Registry) BatchDeletePersons(ctx context.Context, personIDs []string) (deleted int, failed []string) {
	failed = make([]string, 0)
	if len(personIDs) == 0 {
		return 0, failed
	}
	db := r.db(ctx)
	if db == nil || !hasPersonInfoTable(db) {
		return 0, append(failed, personIDs...)
	}
	state, err := r.IdentityState(ctx)
	if err != nil {
		return 0, append(failed, personIDs...)
	}

	type batchItem struct {
		raw      string
		resolved string
	}
	items := make([]batchItem, len(personIDs))
	uniqueResolved := make([]string, 0, len(personIDs))
	seenUnique := make(map[string]struct{}, len(personIDs))
	for i, raw := range personIDs {
		if strings.TrimSpace(raw) == "" {
			items[i] = batchItem{raw: raw}
			continue
		}
		resolved := state.ResolvePersonID(raw)
		items[i] = batchItem{raw: raw, resolved: resolved}
		if _, ok := seenUnique[resolved]; !ok {
			seenUnique[resolved] = struct{}{}
			uniqueResolved = append(uniqueResolved, resolved)
		}
	}
	if len(uniqueResolved) == 0 {
		return 0, append(failed, personIDs...)
	}

	const batchChunkSize = 500
	existing := make(map[string]struct{}, len(uniqueResolved))
	for start := 0; start < len(uniqueResolved); start += batchChunkSize {
		end := min(start+batchChunkSize, len(uniqueResolved))
		var found []string
		if err := db.WithContext(ctx).Model(&PersonInfo{}).
			Where("person_id IN ?", uniqueResolved[start:end]).
			Pluck("person_id", &found).Error; err != nil {
			return 0, append(failed, personIDs...)
		}
		for _, id := range found {
			existing[id] = struct{}{}
		}
	}

	toDelete := make([]string, 0, len(existing))
	claimed := make(map[string]struct{}, len(existing))
	for _, item := range items {
		if item.resolved == "" {
			failed = append(failed, item.raw)
			continue
		}
		if _, exists := existing[item.resolved]; !exists {
			failed = append(failed, item.raw)
			continue
		}
		if _, dup := claimed[item.resolved]; dup {
			failed = append(failed, item.raw)
			continue
		}
		claimed[item.resolved] = struct{}{}
		toDelete = append(toDelete, item.resolved)
	}
	if len(toDelete) == 0 {
		return 0, failed
	}

	deleteErr := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for start := 0; start < len(toDelete); start += batchChunkSize {
			end := min(start+batchChunkSize, len(toDelete))
			if err := tx.Where("person_id IN ?", toDelete[start:end]).Delete(&PersonInfo{}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if deleteErr != nil {
		return 0, append(make([]string, 0, len(personIDs)), personIDs...)
	}
	return len(toDelete), failed
}
