package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/pkg/telegram"
)

type avatarRepository interface {
	IsCurrent(context.Context, string, int64, int64, int64) (bool, error)
	BeginAvatarUpload(context.Context, string, int64, int64, int64) error
	CancelAvatarUpload(context.Context, string, int64) error
	Save(context.Context, string, int64, int64, int64) error
}

func (s *MigrationService) SyncAvatars(ctx context.Context) error {
	var result error
	groupSources := make(map[int64]int)
	for _, groupID := range s.cfg.ChannelMappings {
		groupSources[groupID]++
	}

	for channelID, groupID := range s.cfg.ChannelMappings {
		if groupSources[groupID] != 1 {
			result = errors.Join(result, fmt.Errorf("VK group %d has multiple Telegram sources for its avatar", groupID))
			continue
		}
		if blocked, err := s.postRepo.HasPendingDocumentSave(ctx, channelID, groupID); err != nil || blocked {
			result = errors.Join(result, err)
			continue
		}

		result = errors.Join(result, s.syncAvatar(ctx, "group", channelID, groupID,
			s.tgClient.ChannelAvatar, s.vkClient.SetGroupAvatar))
	}

	for telegramChatID, vkChatID := range s.cfg.VKChatMappings {
		result = errors.Join(result, s.syncAvatar(ctx, "chat", telegramChatID, vkChatID,
			s.tgClient.ChatAvatar, s.vkClient.SetChatAvatar))
	}

	return result
}

func (s *MigrationService) syncAvatar(ctx context.Context, kind string, sourceID, targetID int64,
	get func(context.Context, int64) (*telegram.Avatar, error), set func(context.Context, int64, []byte) error,
) error {
	avatar, err := get(ctx, sourceID)
	if err != nil {
		return fmt.Errorf("get Telegram avatar for %d: %w", sourceID, err)
	}

	if avatar == nil {
		return nil
	}

	current, err := s.avatarRepo.IsCurrent(ctx, kind, targetID, sourceID, avatar.PhotoID)
	if err != nil || current {
		return err
	}

	data, err := s.tgClient.DownloadAvatar(ctx, avatar)
	if err != nil {
		return err
	}

	image, err := convertMedia(ctx, data, ".jpg", []string{"-format_whitelist", "jpeg_pipe,png_pipe,webp_pipe"},
		[]string{"-vf", "scale=640:640:force_original_aspect_ratio=increase,crop=640:640,setsar=1",
			"-frames:v", "1", "-q:v", "3", "-threads", "1"})
	if err != nil {
		return err
	}

	cancelUpload := func(ctx context.Context) error { return s.avatarRepo.CancelAvatarUpload(ctx, kind, targetID) }
	if err := reserveVKOperation(ctx, func(ctx context.Context) error {
		return s.avatarRepo.BeginAvatarUpload(ctx, kind, targetID, sourceID, avatar.PhotoID)
	}, cancelUpload); err != nil {
		return err
	}

	err = set(ctx, targetID, image)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err != nil {
		if uploadRejected(err) {
			err = errors.Join(err, cancelUpload(saveCtx))
		}

		return fmt.Errorf("set VK %s %d avatar: %w", kind, targetID, err)
	}

	if err := s.retryOperation(saveCtx, func() error {
		return s.avatarRepo.Save(saveCtx, kind, targetID, sourceID, avatar.PhotoID)
	}); err != nil {
		return fmt.Errorf("save installed VK %s %d avatar for Telegram photo %d: %w", kind, targetID, avatar.PhotoID, err)
	}

	s.log.Info("Avatar migrated", "telegram_source_id", sourceID, "vk_target_type", kind, "vk_target_id", targetID)

	return nil
}
