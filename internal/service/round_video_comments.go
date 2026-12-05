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
	return s.repairRoundVideoAttachments(ctx, repo, post, comment, -1)
}

func (s *MigrationService) repairRoundVideoAttachments(ctx context.Context, repo commentRepository, post *domain.Post, comment *domain.Comment, position int) error {
	if comment.VKPublicationPending {
		return fmt.Errorf("comment %d has an unresolved VK publication", comment.TelegramMessageID)
	}

	attachmentList := comment.VKAttachment
	if comment.VKRepairAttachment != "" {
		attachmentList = comment.VKRepairAttachment
	}
	var existingAttachments []string
	if attachmentList != "" {
		existingAttachments = strings.Split(attachmentList, ",")
	}

	// Extract video attachments from existing ones
	var videoAttachments []string
	for i, att := range existingAttachments {
		if (position < 0 || position == i) && (strings.HasPrefix(att, "video") || strings.HasPrefix(att, "clip")) {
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
	preparedVideos, err := s.vkClient.PrepareCommentVideos(ctx, formattedVideos)
	if err != nil {
		return err
	}
	if len(preparedVideos) != len(formattedVideos) {
		return fmt.Errorf("VK did not return all attachable videos for comment %d (expected %d, got %d)",
			vkCommentIDs[0], len(formattedVideos), len(preparedVideos))
	}

	// Replace videos at their original positions.
	videoIdx := 0
	for i, att := range existingAttachments {
		if (position < 0 || position == i) && (strings.HasPrefix(att, "video") || strings.HasPrefix(att, "clip")) {
			existingAttachments[i] = preparedVideos[videoIdx]
			videoIdx++
		}
	}

	guid := commentPublicationGUID(post.VKGroupID, post.VKPostID, comment)
	mapping := domain.ChannelMapping{TelegramChannelID: post.TelegramChannelID, VKGroupID: post.VKGroupID}
	text, _, err := s.rewritePostLinks(ctx, mapping, comment.Text)
	if err != nil {
		return err
	}
	parts := PlanCommentAttachmentBatches(comment.TelegramHeader, text, existingAttachments, 0, guid)
	if len(vkCommentIDs) > len(parts) {
		return fmt.Errorf("VK comment ID count (%d) exceeds parts count (%d)", len(vkCommentIDs), len(parts))
	}

	updatedAttachment := strings.Join(existingAttachments, ",")
	if len(vkCommentIDs) < len(parts) {
		if comment.TelegramReplyToID > 0 {
			parent, known, complete, err := repo.FindCommentParent(ctx, post.ID, comment.TelegramReplyToID)
			if err != nil {
				return fmt.Errorf("find parent of Telegram comment %d: %w", comment.TelegramMessageID, err)
			}
			if !known || !complete {
				return fmt.Errorf("Telegram comment %d is waiting for parent %d", comment.TelegramMessageID, comment.TelegramReplyToID)
			}
			for i := range parts {
				parts[i].ReplyToID = parent
			}
		}
		if err := checkCommentChronology(ctx, repo, post.ID, comment); err != nil {
			return fmt.Errorf("parts count (%d) exceeds VK comment ID count (%d): %w", len(parts), len(vkCommentIDs), err)
		}
		if comment.VKRepairAttachment == "" {
			if err := repo.SaveRepairAttachment(ctx, comment.ID, updatedAttachment); err != nil {
				return err
			}
		}
		for _, part := range parts[len(vkCommentIDs):] {
			vkCommentIDs, err = s.createCommentPart(ctx, repo, post.VKGroupID, post.VKPostID, comment, part, vkCommentIDs)
			if err != nil {
				return err
			}
		}
	}

	// Edit each VK comment with the appropriate attachment batches
	for i, vkID := range vkCommentIDs {
		if position >= 0 && position/vkMaxAttachmentsPerComment != i {
			continue
		}
		part := parts[i]
		if err := s.vkClient.VerifyCommentTarget(ctx, post.VKGroupID, post.VKPostID, vkID); err != nil {
			return fmt.Errorf("verify VK comment %d before round video repair: %w", vkID, err)
		}
		if err := s.vkClient.EditComment(ctx, post.VKGroupID, vkID, part.Text, part.Attachments...); err != nil {
			return fmt.Errorf("repair round video in VK comment %d: %w", vkID, err)
		}
		if err := s.vkClient.VerifyComment(ctx, post.VKGroupID, post.VKPostID, vkID, part.Attachments...); err != nil {
			return fmt.Errorf("verify repaired VK comment %d: %w", vkID, err)
		}
	}

	// Save the repaired attachments back to DB
	if err := repo.SaveRoundVideoRepair(context.WithoutCancel(ctx), comment, updatedAttachment, parts[0].Text, ""); err != nil {
		return err
	}

	return nil
}

func (s *MigrationService) RepairRoundVideoComment(ctx context.Context, repo commentRepository, post *domain.Post, messageID int) error {
	return s.repairRoundVideoComment(ctx, repo, post, messageID)
}
