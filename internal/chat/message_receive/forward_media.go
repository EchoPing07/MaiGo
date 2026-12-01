package messagereceive

import (
	"context"
	"fmt"
	"net/http"

	imagesystem "MaiGo/internal/chat/image_system"
	voicesystem "MaiGo/internal/chat/voice_system"
	"MaiGo/internal/common/data_models/messagecomponent"
	"MaiGo/internal/common/database"
	"MaiGo/internal/common/media"

	"gorm.io/gorm"
)

// PersistForwardMedia 保存转发节点中的图片和语音原件，并回填组件的哈希。
func PersistForwardMedia(ctx context.Context, tx *gorm.DB, forwards []messagecomponent.ForwardNodeComponent) ([]media.Ref, error) {
	store := forwardMediaStore{tx: tx}
	for _, forward := range forwards {
		if err := store.save(ctx, forward); err != nil {
			return nil, err
		}
	}
	return store.refs, nil
}

type forwardMediaStore struct {
	tx     *gorm.DB
	images *imagesystem.Manager
	refs   []media.Ref
}

func (s *forwardMediaStore) save(ctx context.Context, forward messagecomponent.ForwardNodeComponent) error {
	for _, node := range forward.ForwardComponents {
		for index, component := range node.Content {
			var err error
			switch item := component.(type) {
			case messagecomponent.ForwardNodeComponent:
				err = s.save(ctx, item)
			case messagecomponent.ImageComponent:
				err = s.saveImage(ctx, &item.ByteComponent, false)
				node.Content[index] = item
			case messagecomponent.EmojiComponent:
				err = s.saveImage(ctx, &item.ByteComponent, true)
				node.Content[index] = item
			case messagecomponent.VoiceComponent:
				if len(item.Binary) > 0 {
					item.Hash, err = voicesystem.StoreVoiceTx(s.tx, memory.InstanceRoot(), item.Binary)
					node.Content[index] = item
				}
			}
			if err != nil {
				return fmt.Errorf("保存转发媒体失败: %w", err)
			}
		}
	}
	return nil
}

func (s *forwardMediaStore) saveImage(ctx context.Context, item *messagecomponent.ByteComponent, sticker bool) error {
	if len(item.Binary) == 0 {
		return nil
	}
	if s.images == nil {
		manager, err := imagesystem.NewManager(imagesystem.ManagerOptions{
			Store: imagesystem.NewGORMStore(s.tx), Root: memory.InstanceRoot(), SkipLegacyCleanup: true,
		})
		if err != nil {
			return err
		}
		s.images = manager
	}
	image, err := s.images.EnsureImageSaved(ctx, item.Binary)
	if err != nil {
		return err
	}
	item.Hash = image.FileHash
	s.refs = append(s.refs, media.Ref{
		Hash: item.Hash, Path: image.FullPath, Mime: http.DetectContentType(item.Binary),
		Bytes: int64(len(item.Binary)), Sticker: sticker,
	})
	return nil
}
