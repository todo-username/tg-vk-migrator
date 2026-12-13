package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
)

// LinkExistingPost сохраняет ручную привязку и текущие комментарии Telegram до того, как пост станет виден фоновой проверке.
func (r *PostRepository) LinkExistingPost(ctx context.Context, post *domain.Post, vkPostID int64, comments []domain.Comment) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE posts p
		SET vk_post_id = $2, status = 'completed', migrated_at = NOW(),
		    error_message = NULL, retry_after = NULL, comment_mode = COALESCE(p.comment_mode, NULLIF($3, ''), 'all')
		WHERE p.id = $1 AND COALESCE(p.vk_post_id, 0) = 0 AND p.status <> 'processing'
		  AND (p.comment_mode IS NULL OR p.comment_mode = $3) AND NOT p.vk_publication_pending
		  AND NOT EXISTS (SELECT 1 FROM posts other
		                  WHERE other.vk_group_id = p.vk_group_id AND other.vk_post_id = $2)`,
		post.ID, vkPostID, post.CommentMode)
	if err != nil {
		return err
	}

	count, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if count != 1 {
		return fmt.Errorf("cannot link VK post %d: it is already linked or Telegram post is processing", vkPostID)
	}

	if len(comments) == 0 {
		return tx.Commit()
	}

	ids := make([]int32, 0, len(comments))
	dates := make([]time.Time, 0, len(comments))

	for _, comment := range comments {
		ids = append(ids, int32(comment.TelegramMessageID))
		dates = append(dates, comment.CreatedAt)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO comments (post_id, telegram_message_id, text, created_at, status)
		SELECT $1, message_id, '', MIN(created_at), 'completed'
		FROM unnest($2::int[], $3::timestamptz[]) AS snapshot(message_id, created_at)
		GROUP BY message_id
		ON CONFLICT (post_id, telegram_message_id) DO UPDATE
		SET status = 'completed', retry_after = NULL, error_message = NULL
		WHERE comments.status <> 'completed'`, post.ID, ids, dates)
	if err != nil {
		return err
	}

	return tx.Commit()
}
