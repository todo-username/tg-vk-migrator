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

	// Parse all video attachments from VKAttachment
	var attachments []string
	var videoIDs []string
	if comment.VKAttachment != "" {
		parts := strings.Split(comment.VKAttachment, ",")
		for _, part := range parts {
			id, video := strings.CutPrefix(part, "video")
			if video && !strings.ContainsRune(id, ',') {
				videoIDs = append(videoIDs, id)
			}
		}
	}

	// Convert video{owner}_{id} to video-{owner}_{id} for comments
	for _, id := range videoIDs {
		attachments = append(attachments, commentAttachmentFormat("video"+id))
	}

	if len(attachments) == 0 {
		return nil
	}

	// Get all VK comment IDs (for batched comments)
	vkCommentIDs := comment.VKCommentIDs
	if len(vkCommentIDs) == 0 {
		vkCommentIDs = []int64{comment.VKCommentID}
	}

	// Prepare all video attachments
	preparedAttachments, fallback, err := s.vkClient.PrepareCommentVideos(ctx, attachments)
	if err != nil {
		return err
	}
	if fallback != "" || len(preparedAttachments) != len(attachments) {
		return fmt.Errorf("VK did not return all attachable videos for comment %d (expected %d, got %d)",
			vkCommentIDs[0], len(attachments), len(preparedAttachments))
	}

	// Edit each VK comment with full attachments list
	for i, vkID := range vkCommentIDs {
		// For subsequent comments in a batch, we need to preserve the original text
		// For now, use empty text for subsequent comments (they're replies)
		msg := ""
		if i == 0 && comment.Text != "" {
			msg = comment.Text
		}

		if err := s.vkClient.EditComment(ctx, post.VKGroupID, vkID, msg, preparedAttachments...); err != nil {
			return fmt.Errorf("repair round video in VK comment %d: %w", vkID, err)
		}
	}

	// Save the repaired attachments back to DB
	updatedAttachment := strings.Join(attachments, ",")
	if err := repo.SaveRoundVideoRepair(context.WithoutCancel(ctx), comment, updatedAttachment, comment.Text, ""); err != nil {
		return err
	}

	return nil
}
