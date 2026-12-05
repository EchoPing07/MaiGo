package hostadapter

// 宿主人物主档（person_info）与历史消息称呼（mai_messages）适配器

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm"

	"MaiGo/internal/A_memorix/core/utils"
	"MaiGo/internal/common/database"
	"MaiGo/internal/person_info/identity"
	personschema "MaiGo/internal/person_info/schema"
)

// NativePersonIdentitySource 使用宿主主库（person_info / mai_messages）适配人物画像与摘要身份端口
type NativePersonIdentitySource struct {
	db *gorm.DB
}

var _ utils.PersonProfileIdentitySource = (*NativePersonIdentitySource)(nil)

// NewNativePersonIdentitySource 创建基于宿主 GORM DB 的人物身份数据源
func NewNativePersonIdentitySource(db *gorm.DB) *NativePersonIdentitySource {
	return &NativePersonIdentitySource{db: db}
}

// ResolvePersonID 对齐 get_person_id：归一适配器平台前缀并解析用户标识后生成 MD5(platform_userID)
func (s *NativePersonIdentitySource) ResolvePersonID(platform, userID string) string {
	rawPlatform := strings.TrimSpace(platform)
	normalizedPlatform := rawPlatform
	if parts := strings.SplitN(rawPlatform, "-", 3); len(parts) > 1 {
		normalizedPlatform = parts[1]
	}
	userID = strings.TrimSpace(userID)
	if normalizedPlatform == "" || userID == "" {
		return ""
	}
	if s != nil && s.db != nil {
		if state, err := identity.LoadDatabase(context.Background(), s.db, ""); err == nil {
			userID = state.ResolveUserID(rawPlatform, userID)
		}
	}
	return identity.PersonID(normalizedPlatform, userID)
}

// GetPersonProfilePersonInfo 按 person_id 精确读取人物主档，不存在返回 nil
func (s *NativePersonIdentitySource) GetPersonProfilePersonInfo(ctx context.Context, personID string) (*utils.PersonProfilePersonInfo, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	pid := strings.TrimSpace(personID)
	if pid == "" {
		return nil, nil
	}
	if !s.db.WithContext(ctx).Migrator().HasTable((personschema.PersonInfo{}).TableName()) {
		return nil, nil
	}
	var record personschema.PersonInfo
	err := s.db.WithContext(ctx).Where("person_id = ?", pid).Limit(1).First(&record).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := personInfoToUtils(record)
	return &out, nil
}

// FindPersonProfileCandidates 按称呼模糊检索候选主档，精确筛选由 PersonProfileService 完成
func (s *NativePersonIdentitySource) FindPersonProfileCandidates(ctx context.Context, keyword string) ([]utils.PersonProfilePersonInfo, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	key := strings.TrimSpace(keyword)
	if key == "" {
		return nil, nil
	}
	if !s.db.WithContext(ctx).Migrator().HasTable((personschema.PersonInfo{}).TableName()) {
		return nil, nil
	}
	likePattern := "%" + escapeSQLiteLike(key) + "%"
	var rows []personschema.PersonInfo
	if err := s.db.WithContext(ctx).Where(
		"person_name = ? OR user_nickname = ? OR group_cardname LIKE ? ESCAPE '\\'",
		key, key, likePattern,
	).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]utils.PersonProfilePersonInfo, 0, len(rows))
	for _, row := range rows {
		out = append(out, personInfoToUtils(row))
	}
	return out, nil
}

// SummaryPersonProfile 查询人物主档的称呼与群名片供摘要身份登记使用
func (s *NativePersonIdentitySource) SummaryPersonProfile(ctx context.Context, personID string) (utils.PersonProfileRow, bool) {
	record, err := s.GetPersonProfilePersonInfo(ctx, personID)
	if err != nil || record == nil {
		return utils.PersonProfileRow{}, false
	}
	return utils.PersonProfileRow{
		PersonName:     strings.TrimSpace(record.PersonName),
		UserNickname:   strings.TrimSpace(record.UserNickname),
		GroupCardNames: utils.ParsePersonProfileGroupNicks(record.GroupCardname),
	}, true
}

// HistoricalNicknames 查询指定用户历史消息中的昵称与群名片
func (s *NativePersonIdentitySource) HistoricalNicknames(ctx context.Context, platform, identityPlatform, userID string) ([]string, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, nil
	}
	if !s.db.WithContext(ctx).Migrator().HasTable((memory.MessageLog{}).TableName()) {
		return nil, nil
	}
	platforms := make([]string, 0, 2)
	if trimmed := strings.TrimSpace(platform); trimmed != "" {
		platforms = append(platforms, trimmed)
	}
	if trimmed := strings.TrimSpace(identityPlatform); trimmed != "" && trimmed != strings.TrimSpace(platform) {
		platforms = append(platforms, trimmed)
	}
	if len(platforms) == 0 {
		return nil, nil
	}
	var rows []struct {
		UserNickname string `gorm:"column:user_nickname"`
		UserCardname string `gorm:"column:user_cardname"`
	}
	err := s.db.WithContext(ctx).
		Model(&memory.MessageLog{}).
		Select("DISTINCT user_nickname, user_cardname").
		Where("platform IN ? AND (external_user_id = ? OR CAST(user_id AS TEXT) = ?)", platforms, userID, userID).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows)*2)
	seen := make(map[string]struct{}, len(rows)*2)
	for _, row := range rows {
		for _, candidate := range []string{row.UserNickname, row.UserCardname} {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			if _, exists := seen[trimmed]; exists {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out, nil
}

func personInfoToUtils(record personschema.PersonInfo) utils.PersonProfilePersonInfo {
	personName := ""
	if record.PersonName != nil {
		personName = strings.TrimSpace(*record.PersonName)
	}
	var groupCardname any
	if record.GroupCardname != nil {
		groupCardname = *record.GroupCardname
	}
	return utils.PersonProfilePersonInfo{
		PersonID:      strings.TrimSpace(record.PersonID),
		PersonName:    personName,
		UserNickname:  strings.TrimSpace(record.UserNickname),
		GroupCardname: groupCardname,
		UserID:        strings.TrimSpace(record.UserID),
	}
}

func escapeSQLiteLike(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(value)
}
