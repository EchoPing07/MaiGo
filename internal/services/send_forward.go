package services

import (
	"context"
	"fmt"

	messagereceive "MaiGo/internal/chat/message_receive"
	"MaiGo/internal/common/data_models/messagecomponent"
	"MaiGo/internal/common/database"

	"gorm.io/gorm"
)

func storeSentForward(ctx context.Context, db *gorm.DB, row *memory.MessageLog, forward messagecomponent.ForwardNodeComponent, drafts []messagereceive.ForwardDraft) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		refs, err := messagereceive.PersistForwardMedia(ctx, tx, []messagecomponent.ForwardNodeComponent{forward})
		if err != nil {
			return err
		}
		raw, err := messagecomponent.EncodeDBRecord(&messagecomponent.MessageSequence{
			Components: []messagecomponent.Component{forward},
		})
		if err != nil {
			return err
		}
		row.RawContent, row.MediaRefs = raw, refs
		if err := tx.Create(row).Error; err != nil {
			return fmt.Errorf("写入已发送的合并转发失败: %w", err)
		}
		return messagereceive.SaveForwardDrafts(tx, row.ID, drafts)
	})
}
