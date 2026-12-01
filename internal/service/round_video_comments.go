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

	// Parse existing attachments from vk_attachment field
	var existingAttachments []string
	if comment.VKAttachment != "" {
		existingAttachments = strings.Split(comment.VKAttachment, ",")
	}

	// Extract video attachments from existing ones
	var videoAttachments []string
	for _, att := range existingAttachments {
		if strings.HasPrefix(att, "video") || strings.HasPrefix(att, "clip") {
			videoAttachments = append(videoAttachments, att)
		}
	}

	// Convert video attachments to comment-friendly format (video-{owner}_{id})
	var formattedVideos []string
	for _, att := range videoAttachments {
		formattedVideos = append(formattedVideos, commentAttachmentFormat(att))
	}

	if len(formattedVideos) == 0 {
		return nil
	}

	// Get all VK comment IDs (for batched comments)
	vkCommentIDs := comment.VKCommentIDs
	if len(vkCommentIDs) == 0 {
		vkCommentIDs = []int64{comment.VKCommentID}
	}

	// Prepare video attachments (handle conversion, fallback detection)
	preparedVideos, fallback, err := s.vkClient.PrepareCommentVideos(ctx, formattedVideos)
	if err != nil {
		return err
	}
	if fallback != "" || len(preparedVideos) != len(formattedVideos) {
		return fmt.Errorf("VK did not return all attachable videos for comment %d (expected %d, got %d)",
			vkCommentIDs[0], len(formattedVideos), len(preparedVideos))
	}

	// Reconstruct full attachment list: replace video attachments with prepared ones
	// while preserving non-video attachments and respecting 2-attachment limit
	// Use index-based matching for correct correspondence between Telegram and VK attachments
	var fullAttachments []string
	videoIdx := 0

	for _, att := range existingAttachments {
		if len(fullAttachments) >= vkMaxAttachmentsPerComment {
			break // Respect 2-attachment limit per comment
		}
		if strings.HasPrefix(att, "video") || strings.HasPrefix(att, "clip") {
			// Replace video/clip at this index with prepared video at the same index
			if videoIdx < len(preparedVideos) {
				fullAttachments = append(fullAttachments, preparedVideos[videoIdx])
				videoIdx++
			}
		} else {
			fullAttachments = append(fullAttachments, att)
		}
	}

	// Add any remaining prepared videos that weren't in existing attachments
	// but only if we have space and they weren't already added
	for videoIdx < len(preparedVideos) && len(fullAttachments) < vkMaxAttachmentsPerComment {
		newAtt := preparedVideos[videoIdx]
		alreadyPresent := false
		for _, att := range fullAttachments {
			if att == newAtt {
				alreadyPresent = true
				break
			}
		}
		if !alreadyPresent {
			fullAttachments = append(fullAttachments, newAtt)
		}
		videoIdx++
	}

	// Edit each VK comment with full attachments list
	for i, vkID := range vkCommentIDs {
		// For subsequent comments in a batch, text is empty (they're replies to first part)
		msg := ""
		if i == 0 && comment.Text != "" {
			msg = comment.Text
		}

		if err := s.vkClient.EditComment(ctx, post.VKGroupID, vkID, msg, fullAttachments...); err != nil {
			return fmt.Errorf("repair round video in VK comment %d: %w", vkID, err)
		}
	}

	// Save the repaired attachments back to DB
	updatedAttachment := strings.Join(fullAttachments, ",")
	if err := repo.SaveRoundVideoRepair(context.WithoutCancel(ctx), comment, updatedAttachment, comment.Text, ""); err != nil {
		return err
	}

	return nil
}
