package service

import (
	"context"
	"fmt"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func commentMediaPosition(comment *domain.Comment, members map[int][]telegram.Media, messageID, index, attachmentCount int) (int, error) {
	ids := comment.TelegramAlbumIDs
	if len(ids) == 0 {
		ids = []int{messageID}
	}

	position, matched := 0, -1
	for _, member := range ids {
		media, ok := members[member]
		if !ok || len(media) == 0 {
			return 0, fmt.Errorf("cannot locate attachment in comment %d: Telegram album member %d unavailable", comment.ID, member)
		}

		for _, item := range media {
			if member == messageID && item.Index == index {
				matched = position
			}
			position++
		}
	}

	if matched >= 0 {
		if (len(ids) > 1 || len(members[messageID]) > 1) && position != attachmentCount {
			return 0, fmt.Errorf("Telegram layout has %d attachments but comment %d has %d saved", position, comment.ID, attachmentCount)
		}

		return matched, nil
	}

	return 0, fmt.Errorf("cannot locate attachment %d of Telegram message %d in comment %d", index, messageID, comment.ID)
}

func (s *MigrationService) downloadRepairMedia(ctx context.Context, post *domain.Post, threadID int, reply telegram.Comment, index int) (*telegram.DownloadedFile, error) {
	if len(reply.Media) == 1 && index == 0 {
		return s.tgClient.DownloadCommentMedia(ctx, post.TelegramChannelID, threadID, reply.MessageID, s.cfg.MaxFileSizeBytes())
	}

	var selected *telegram.DownloadedFile
	ordinal := 0

	err := s.tgClient.VisitCommentAttachments(ctx, post.TelegramChannelID, threadID, reply.MessageID, vkMaxAttachments, s.cfg.MaxFileSizeBytes(), func(download func() (*telegram.DownloadedFile, error)) error {
		current := ordinal
		ordinal++
		if current < len(reply.Media) && reply.Media[current].Index == index {
			var err error
			selected, err = download()

			return err
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if selected == nil || ordinal != len(reply.Media) {
		return nil, fmt.Errorf("attachment layout of Telegram comment %d changed during repair", reply.MessageID)
	}

	return selected, nil
}
