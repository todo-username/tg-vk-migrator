package service

import (
	"context"
	"fmt"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
)

func (s *MigrationService) linkExistingPosts(ctx context.Context, mapping domain.ChannelMapping) error {
	for _, existing := range s.cfg.ExistingPosts {
		if existing.TelegramChannelID != mapping.TelegramChannelID || existing.VKGroupID != mapping.VKGroupID {
			continue
		}

		if err := s.linkExistingPost(ctx, existing); err != nil {
			return fmt.Errorf("link Telegram message %d to VK post %d: %w", existing.TelegramMessageID, existing.VKPostID, err)
		}
	}

	return nil
}

func (s *MigrationService) linkExistingPost(ctx context.Context, existing config.ExistingPost) error {
	post, err := s.postRepo.GetByTelegramMessage(ctx, existing.TelegramChannelID, existing.VKGroupID, existing.TelegramMessageID)
	if err != nil {
		return fmt.Errorf("find Telegram post (use the first message ID for an album): %w", err)
	}

	if post.VKPostID == existing.VKPostID {
		return nil
	}

	if post.VKPostID > 0 {
		return fmt.Errorf("Telegram post already points to VK post %d", post.VKPostID)
	}

	if err := s.vkClient.CheckWallPost(ctx, existing.VKGroupID, existing.VKPostID); err != nil {
		return err
	}

	if post.CommentMode == "" {
		post.CommentMode = s.newPostCommentMode()
	}

	var comments []domain.Comment
	if post.CommentMode != domain.CommentModeNone {
		ids, err := s.commentMessageIDs(ctx, post)
		if err != nil {
			return err
		}

		threads, err := s.tgClient.GetCommentThreads(ctx, post.TelegramChannelID, ids)
		if err != nil {
			return err
		}

		if thread := firstCommentThread(ids, threads); thread.MessageID != 0 {
			replies, err := s.tgClient.GetComments(ctx, post.TelegramChannelID, thread.MessageID)
			if err != nil {
				return err
			}

			if post.CommentMode == domain.CommentModeDiscussion {
				replies, err = s.discussionComments(ctx, post.TelegramChannelID, ids, replies)
				if err != nil {
					return err
				}
			}

			for _, reply := range replies {
				comments = append(comments, domain.Comment{TelegramMessageID: reply.MessageID, CreatedAt: reply.Date})
			}
		}
	}

	if err := s.postRepo.LinkExistingPost(ctx, post, existing.VKPostID, comments); err != nil {
		return err
	}

	s.log.Info("Existing VK post linked", "telegram_channel_id", post.TelegramChannelID,
		"telegram_message_id", post.TelegramMessageID, "vk_group_id", post.VKGroupID,
		"vk_post_id", existing.VKPostID, "existing_comments", len(comments))

	return nil
}
