package repository

import (
	"context"

	"github.com/telegram-vk-migrator/internal/domain"
)

func (r *PostRepository) LegacyCommentVideos(ctx context.Context, mapping domain.ChannelMapping) ([]domain.Comment, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT c.id, c.vk_comment_id, c.vk_attachment, c.text, c.telegram_header
		FROM comments c JOIN posts p ON p.id = c.post_id
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2
		  AND c.status = 'completed' AND c.vk_comment_id > 0 AND NOT c.vk_video_recovery_checked
		  AND c.vk_attachment ~ '^video-?[0-9]+_[0-9]+$'
		ORDER BY c.id DESC LIMIT 20`, mapping.TelegramChannelID, mapping.VKGroupID)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	var comments []domain.Comment
	for rows.Next() {
		var comment domain.Comment
		if err := rows.Scan(&comment.ID, &comment.VKCommentID, &comment.VKAttachment, &comment.Text, &comment.TelegramHeader); err != nil {
			return nil, err
		}

		comments = append(comments, comment)
	}

	return comments, rows.Err()
}

func (r *PostRepository) RecordLegacyCommentVideo(ctx context.Context, id int64, edit *domain.PostLinkEdit) error {
	data, err := linkEditJSON(edit)
	if err != nil {
		return err
	}

	_, err = r.db.ExecContext(ctx, `
		WITH checked AS (
			UPDATE comments SET vk_video_recovery_checked = TRUE
			WHERE id = $1 AND NOT vk_video_recovery_checked
			  AND vk_repair_attachment = '' AND NOT vk_publication_pending
			RETURNING post_id, vk_comment_id
		)
		INSERT INTO post_link_edits (post_id, vk_comment_id, payload)
		SELECT post_id, vk_comment_id, $2::jsonb FROM checked WHERE $2::jsonb IS NOT NULL
		ON CONFLICT (post_id, vk_comment_id) DO UPDATE
		SET payload = post_link_edits.payload || EXCLUDED.payload, next_attempt_at = NOW()`, id, data)

	return err
}
