package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
)

func (s *MigrationService) repairRoundVideoComment(ctx context.Context, repo *repository.CommentRepository, post *domain.Post, messageID int) error {
	comment, err := repo.GetPublishedCommentWithAttachment(ctx, post.ID, messageID, "video")
	if err != nil || comment == nil {
		return err
	}
	id, video := strings.CutPrefix(comment.VKAttachment, "video")
	if !video || strings.ContainsRune(id, ',') {
		return nil
	}
	// Convert video{owner}_{id} to video-{owner}_{id} for comments
	attachment := commentAttachmentFormat("video" + id)
	text, link, err := s.vkClient.CommentWithOnlyVideoLink(ctx, post.VKGroupID, comment.VKCommentID, id)
	if err != nil || link == "" {
		return err
	}

	attachments, fallback, err := s.vkClient.PrepareCommentVideos(ctx, []string{attachment})
	if err != nil {
		return err
	}
	if fallback != "" || len(attachments) != 1 {
		return fmt.Errorf("VK did not return an attachable video for comment %d", comment.VKCommentID)
	}
	if err := s.vkClient.EditComment(ctx, post.VKGroupID, comment.VKCommentID, text, attachments...); err != nil {
		return fmt.Errorf("repair round video in VK comment %d: %w", comment.VKCommentID, err)
	}
	return repo.SaveRoundVideoRepair(context.WithoutCancel(ctx), comment, attachments[0], text, link)
}
