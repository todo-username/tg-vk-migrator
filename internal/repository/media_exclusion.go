package repository

import (
	"context"
	"errors"
	"strings"
)

const mediaExclusionMigration = `ALTER TABLE media
	ADD COLUMN IF NOT EXISTS exclusion_reason TEXT NOT NULL DEFAULT '',
	ADD COLUMN IF NOT EXISTS restored_at TIMESTAMPTZ`

// ExcludeAlbumPhoto разрешает не загружать одно конкретное фото ещё не опубликованного альбома.
func (r *MediaRepository) ExcludeAlbumPhoto(ctx context.Context, postID, mediaID int64, postMessage, mediaMessage int, reason string) error {
	reason = strings.TrimSpace(reason)
	if postID <= 0 || mediaID <= 0 || postMessage <= 0 || mediaMessage <= 0 || reason == "" {
		return errors.New("exact post and media IDs and a reason are required")
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, mediaExclusionMigration); err != nil {
		return err
	}

	// Блокировка родительской записи сериализует разрешения для одного альбома.
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM posts
		WHERE id = $1 AND telegram_message_id = $2 AND grouped_id <> 0 AND media_count BETWEEN 2 AND 10
		  AND NOT COALESCE(has_poll, false) AND poll_data IS NULL AND vk_poll_attachment = '' AND NOT vk_poll_pending
		  AND COALESCE(vk_post_id, 0) = 0 AND NOT vk_publication_pending
		  AND media_count = (SELECT COUNT(*) FROM media WHERE post_id = $1)
		  AND status IN ('pending', 'failed') FOR UPDATE`, postID, postMessage).Scan(&id); err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx, `UPDATE media m SET exclusion_reason = $4
		WHERE m.id = $1 AND m.post_id = $2 AND m.telegram_message_id = $3
		  AND m.telegram_file_type = 'photo' AND NOT m.vk_upload_pending
		  AND COALESCE(m.vk_attachment_id, '') = '' AND m.restored_at IS NULL
		  AND m.status IN ('pending', 'failed') AND m.exclusion_reason IN ('', $4)
		  AND NOT EXISTS (SELECT 1 FROM media other WHERE other.post_id = m.post_id
		      AND (other.telegram_file_type NOT IN ('photo', 'video') OR other.vk_upload_pending
		           OR (other.id <> m.id AND other.exclusion_reason <> '' AND other.restored_at IS NULL)))`,
		mediaID, postID, mediaMessage, reason)
	if err := requirePublicationUpdate(result, err, "album photo is not eligible for exclusion"); err != nil {
		return err
	}

	return tx.Commit()
}

// MarkAlbumPhotoRestored сохраняет подтверждение VK, оставляя исходную причину в записи.
func (r *MediaRepository) MarkAlbumPhotoRestored(ctx context.Context, mediaID int64, attachmentID string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE media SET restored_at = COALESCE(restored_at, NOW())
		WHERE id = $1 AND exclusion_reason <> '' AND status = 'completed' AND NOT vk_upload_pending
		  AND vk_attachment_type = 'photo' AND vk_attachment_id = $2`, mediaID, attachmentID)

	return requirePublicationUpdate(result, err, "restored album photo receipt changed")
}
