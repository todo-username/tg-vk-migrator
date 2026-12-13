package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func (s *MigrationService) newPostCommentMode() domain.CommentMode {
	if s.cfg.CommentMode == "" {
		return domain.CommentModeNone
	}

	return s.cfg.CommentMode
}

func (s *MigrationService) discussionComments(ctx context.Context, channelID int64, postIDs []int, replies []telegram.Comment) ([]telegram.Comment, error) {
	if len(replies) == 0 {
		return nil, nil
	}

	linked, err := s.tgClient.LinkedDiscussionID(ctx, channelID)
	if err != nil {
		return nil, fmt.Errorf("resolve linked discussion for Telegram channel %d: %w", channelID, err)
	}

	linked = telegram.RawChannelID(linked)
	if linked == 0 || linked == telegram.RawChannelID(channelID) {
		return nil, nil
	}

	var allowed []telegram.Comment
	excluded := make(map[int]bool)
	for _, reply := range replies {
		if slices.Contains(postIDs, reply.ForwardedChannelPostID) {
			continue
		}

		if telegram.RawChannelID(reply.DiscussionID) != linked ||
			telegram.RawChannelID(reply.SenderChannelID) != linked {
			excluded[reply.MessageID] = true
			continue
		}

		reply.SenderChannelID = linked
		allowed = append(allowed, reply)
	}

	for i := range allowed {
		if excluded[allowed[i].ReplyToID] {
			allowed[i].ReplyToID = 0
		}
	}

	return allowed, nil
}

// commentPublicationAllowed проверяет сохранённый допуск перед созданием новой части в VK.
func commentPublicationAllowed(post *domain.Post, comment *domain.Comment) bool {
	return post.CommentMode != domain.CommentModeNone &&
		(post.CommentMode != domain.CommentModeDiscussion || comment.TelegramSenderChannelID > 0)
}
