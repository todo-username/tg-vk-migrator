package repository

import (
	"context"
	"fmt"
)

const wallVideoPlaybackConfirmationMigration = `ALTER TABLE media ADD COLUMN IF NOT EXISTS vk_playback_confirmation BYTEA`

const wallVideoConfirmationTarget = `
	p.id = m.post_id AND p.id = $1 AND m.id = $2
	AND p.status IN ('pending', 'failed') AND COALESCE(p.vk_post_id, 0) = 0 AND NOT p.vk_publication_pending
	AND m.status = 'completed' AND m.vk_attachment_type = 'video' AND COALESCE(m.vk_attachment_id, '') <> ''
	AND NOT m.vk_upload_pending AND m.vk_video_reservation = '' AND m.exclusion_reason = ''`

// WallVideoConfirmationTarget читает квитанцию готового вложения неопубликованного поста.
func (r *MediaRepository) WallVideoConfirmationTarget(ctx context.Context, postID, mediaID int64) (string, error) {
	var receipt string
	err := r.db.QueryRowContext(ctx, `SELECT m.vk_attachment_id FROM media m JOIN posts p ON p.id = m.post_id
		WHERE `+wallVideoConfirmationTarget, postID, mediaID).Scan(&receipt)
	if err != nil {
		return "", fmt.Errorf("cannot read completed video media %d of unpublished post %d: %w", mediaID, postID, err)
	}

	return receipt, nil
}

// ConfirmWallVideoPlayback сохраняет отпечаток точной квитанции, включая ключ доступа.
func (r *MediaRepository) ConfirmWallVideoPlayback(ctx context.Context, postID, mediaID int64, receipt string) error {
	// Адресная команда может выполняться до первого запуска новой версии мигратора.
	if _, err := r.db.ExecContext(ctx, wallVideoPlaybackConfirmationMigration); err != nil {
		return fmt.Errorf("prepare video confirmation storage: %w", err)
	}

	result, err := r.db.ExecContext(ctx, `UPDATE media m
		SET vk_playback_confirmation = sha256(convert_to(m.vk_attachment_id, 'UTF8'))
		FROM posts p WHERE `+wallVideoConfirmationTarget+` AND m.vk_attachment_id = $3`, postID, mediaID, receipt)

	return requirePublicationUpdate(result, err, fmt.Sprintf("video media %d or unpublished post %d changed during confirmation", mediaID, postID))
}
