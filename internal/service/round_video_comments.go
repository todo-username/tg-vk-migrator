package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
)

func (s *MigrationService) repairRoundVideoComment(ctx context.Context, repo commentRepository, post *domain.Post, messageID int) error {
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
	// while preserving non-video attachments. Use PlanCommentAttachmentBatches
	// for proper splitting respecting the 2-attachment limit.
	var fullAttachments []string
	videoIdx := 0

	for _, att := range existingAttachments {
		if strings.HasPrefix(att, "video") || strings.HasPrefix(att, "clip") {
			// Replace video/clip with prepared video at same index in preparedVideos
			if videoIdx < len(preparedVideos) {
				fullAttachments = append(fullAttachments, preparedVideos[videoIdx])
				videoIdx++
			}
		} else {
			fullAttachments = append(fullAttachments, att)
		}
	}

	// Add any remaining prepared videos that weren't in existing attachments
	for videoIdx < len(preparedVideos) {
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

	// Use PlanCommentAttachmentBatches to split into comment parts
	parts := PlanCommentAttachmentBatches(comment.Text, fullAttachments, 0, "")

	// The loop below indexes parts by VK comment index, so the counts must
	// match. Guard both directions: an extra VK comment would otherwise panic
	// with an out-of-range index, and a missing one is a genuine inconsistency.
	if len(parts) > len(vkCommentIDs) {
		return fmt.Errorf("parts count (%d) exceeds VK comment ID count (%d)", len(parts), len(vkCommentIDs))
	}
	if len(vkCommentIDs) > len(parts) {
		return fmt.Errorf("VK comment ID count (%d) exceeds parts count (%d)", len(vkCommentIDs), len(parts))
	}

	// Edit each VK comment with the appropriate attachment batches
	for i, vkID := range vkCommentIDs {
		part := parts[i]
		if err := s.vkClient.EditComment(ctx, post.VKGroupID, vkID, part.Text, part.Attachments...); err != nil {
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

func (s *MigrationService) RepairRoundVideoComment(ctx context.Context, repo commentRepository, post *domain.Post, messageID int) error {
	return s.repairRoundVideoComment(ctx, repo, post, messageID)
}
