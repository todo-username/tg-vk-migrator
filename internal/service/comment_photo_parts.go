package service

import (
	"context"
	"errors"
	"slices"
)

func exclusionPartWidths(available, position int) []int {
	if available == 0 {
		return []int{0}
	}

	var widths []int
	for start := 0; start <= available; start += vkMaxAttachmentsPerComment {
		width := min(vkMaxAttachmentsPerComment, available+1-start)
		if position >= start && position < start+width {
			width--
		}

		// Последнюю часть, состоявшую только из исключённого фото, публиковать нельзя.
		if width > 0 {
			widths = append(widths, width)
		}
	}

	return widths
}

func plannedCommentParts(ctx context.Context, repo commentRepository, id int64, header, text string, attachments []string,
	replyToID int64, guid string) ([]CommentAttachmentPartInfo, error) {
	exclusion, err := commentPhotoExclusion(ctx, repo, id)
	if err != nil {
		return nil, err
	}

	if exclusion.Restored || len(exclusion.Parts) == 0 {
		return PlanCommentAttachmentBatches(header, text, attachments, replyToID, guid), nil
	}

	if exclusion.Position < 0 || exclusion.Position > len(attachments) ||
		!slices.Equal(exclusion.Parts, exclusionPartWidths(len(attachments), exclusion.Position)) {
		return nil, errors.New("saved excluded photo part layout no longer matches attachments")
	}

	var batches [][]string
	start := 0
	for _, width := range exclusion.Parts {
		batches = append(batches, attachments[start:start+width])
		start += width
	}

	return planCommentParts(header, text, batches, replyToID, guid), nil
}
