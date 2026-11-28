package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
)

func (s *MigrationService) SyncStories(ctx context.Context, mapping domain.ChannelMapping) error {
	stories, err := s.tgClient.ActiveStories(ctx, mapping.TelegramChannelID)
	if err != nil {
		return err
	}
	var result error
	for _, storyID := range stories {
		if ctx.Err() != nil {
			break
		}
		if _, err := s.MigrateStory(ctx, mapping, storyID); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (s *MigrationService) MigrateStory(ctx context.Context, mapping domain.ChannelMapping, storyID int) (_ int64, result error) {
	channelID, groupID := mapping.TelegramChannelID, mapping.VKGroupID
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	uploadResult, claimed, err := s.storyRepo.Claim(ctx, channelID, groupID, storyID)
	if err != nil {
		return 0, err
	}
	if !claimed {
		return s.storyRepo.PublishedID(ctx, channelID, groupID, storyID)
	}
	defer func() {
		if result != nil {
			retryCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			result = errors.Join(result, s.storyRepo.ScheduleRetry(retryCtx, channelID, groupID, storyID))
		}
	}()

	// Recheck visibility before making the story public on VK, including on retries.
	file, expiresAt, err := s.tgClient.DownloadStory(ctx, channelID, storyID, s.cfg.MaxFileSizeBytes())
	if err != nil {
		return 0, err
	}
	ctx, stopAtExpiry := context.WithDeadline(ctx, expiresAt)
	defer stopAtExpiry()
	if uploadResult == "" {
		data, err := prepareStoryMedia(ctx, file.Type == domain.MediaTypeVideo, file.Data)
		if err != nil {
			return 0, fmt.Errorf("prepare Telegram story %d: %w", storyID, err)
		}
		uploadResult, err = s.vkClient.UploadStoryMedia(ctx, groupID, data, file.Type == domain.MediaTypeVideo)
		if err != nil {
			return 0, err
		}
		if err := s.storyRepo.SaveUpload(ctx, channelID, groupID, storyID, uploadResult); err != nil {
			return 0, err
		}
	}

	if err := ctx.Err(); err != nil {
		return 0, err
	}
	vkStoryID, err := s.vkClient.PublishStory(ctx, groupID, uploadResult)
	if err != nil {
		return 0, err
	}
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	if err := s.retryOperation(saveCtx, func() error {
		return s.storyRepo.MarkPublished(saveCtx, channelID, groupID, storyID, vkStoryID)
	}); err != nil {
		return 0, fmt.Errorf("VK story %d was published but could not be saved: %w", vkStoryID, err)
	}
	s.log.Info("Story migrated", "telegram_channel_id", channelID, "telegram_story_id", storyID,
		"vk_group_id", groupID, "vk_story_id", vkStoryID)
	return vkStoryID, nil
}
