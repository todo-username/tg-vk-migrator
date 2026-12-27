package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/telegram-vk-migrator/internal/domain"
)

// ErrVKUploadPending означает, что повтор может продублировать уже выполненную операцию VK.
var ErrVKUploadPending = errors.New("unresolved VK upload")

type MediaRepository struct {
	db *sql.DB
}

func NewMediaRepository(db *sql.DB) *MediaRepository {
	return &MediaRepository{db: db}
}

func createMedia(ctx context.Context, db commentQueries, media *domain.Media) error {
	query := `
		INSERT INTO media (
			post_id, telegram_file_id, telegram_message_id, telegram_media_index, telegram_file_type, status
		) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (post_id, telegram_file_id) DO NOTHING
	`

	_, err := db.ExecContext(ctx, query,
		media.PostID,
		media.TelegramFileID,
		media.TelegramMessageID,
		media.TelegramMediaIndex,
		media.TelegramFileType,
		media.Status,
	)

	return err
}

// GetByPostID возвращает медиа поста в порядке сообщений Telegram (порядок альбома).
func (r *MediaRepository) GetByPostID(ctx context.Context, postID int64) ([]*domain.Media, error) {
	query := `
		SELECT id, post_id, telegram_file_id, telegram_message_id, telegram_media_index, telegram_file_type,
			   COALESCE(vk_attachment_type, ''), COALESCE(vk_attachment_id, ''), status, COALESCE(retry_count, 0), vk_upload_pending, vk_video_reservation, exclusion_reason,
			   exclusion_reason <> '' AND restored_at IS NULL,
			   COALESCE(vk_playback_confirmation = sha256(convert_to(vk_attachment_id, 'UTF8')), FALSE)
		FROM media
		WHERE post_id = $1
		ORDER BY telegram_message_id ASC, telegram_media_index ASC, id ASC
	`

	rows, err := r.db.QueryContext(ctx, query, postID)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	var mediaList []*domain.Media
	for rows.Next() {
		media := &domain.Media{}
		err := rows.Scan(
			&media.ID,
			&media.PostID,
			&media.TelegramFileID,
			&media.TelegramMessageID,
			&media.TelegramMediaIndex,
			&media.TelegramFileType,
			&media.VKAttachmentType,
			&media.VKAttachmentID,
			&media.Status,
			&media.RetryCount,
			&media.VKUploadPending,
			&media.VKVideoReservation,
			&media.ExclusionReason,
			&media.Excluded,
			&media.VKPlaybackConfirmed,
		)
		if err != nil {
			return nil, err
		}
		mediaList = append(mediaList, media)
	}

	return mediaList, rows.Err()
}

func (r *MediaRepository) UpdateStatus(ctx context.Context, mediaID int64, status string, errorMsg string) error {
	query := `
		UPDATE media
		SET status = $1, error_message = $2, retry_count = COALESCE(retry_count, 0) + 1
		WHERE id = $3
	`

	_, err := r.db.ExecContext(ctx, query, status, errorMsg, mediaID)

	return err
}

func (r *MediaRepository) BeginMediaUpload(ctx context.Context, mediaID int64, previousKind, previousID string) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE media SET vk_upload_pending = TRUE WHERE id = $1 AND NOT vk_upload_pending
		  AND COALESCE(vk_attachment_type, '') = $2 AND COALESCE(vk_attachment_id, '') = $3`, mediaID, previousKind, previousID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("media %d has an unresolved VK upload, changed, or is missing", mediaID))
}

func (r *MediaRepository) SaveMediaVideoReservation(ctx context.Context, mediaID int64, video string) error {
	result, err := r.db.ExecContext(ctx, `
		WITH reserved AS (
			UPDATE media SET vk_video_reservation = $2
			WHERE id = $1 AND vk_upload_pending AND vk_video_reservation IN ('', $2)
			RETURNING id
		)
		INSERT INTO media_auto_wall (media_id, video) SELECT id, $2 FROM reserved
		ON CONFLICT (media_id, video) DO UPDATE SET video = EXCLUDED.video`, mediaID, video)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save VK video reservation for media %d", mediaID))
}

func (r *MediaRepository) CancelMediaUpload(ctx context.Context, mediaID int64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE media SET vk_upload_pending = FALSE, vk_video_reservation = '' WHERE id = $1", mediaID)

	return err
}

func (r *MediaRepository) MarkUploaded(ctx context.Context, mediaID int64, vkAttachmentType, vkAttachmentID string) error {
	query := `
		UPDATE media
		SET status = 'completed', vk_upload_pending = FALSE, vk_video_reservation = '',
		    vk_attachment_type = $1,
		    vk_attachment_id = $2,
		    vk_playback_confirmation = NULL,
		    uploaded_at = NOW(),
		    error_message = NULL
		WHERE id = $3
	`

	result, err := r.db.ExecContext(ctx, query, vkAttachmentType, vkAttachmentID, mediaID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save VK upload for missing media %d", mediaID))
}

// SaveDocumentAccessKey дополняет квитанцию без сброса состояния загрузки.
func (r *MediaRepository) SaveDocumentAccessKey(ctx context.Context, mediaID int64, oldID, newID string) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE media SET vk_attachment_id = $1
		WHERE id = $2 AND vk_attachment_type = 'doc' AND vk_attachment_id = $3
		  AND status = 'completed' AND NOT vk_upload_pending`, newID, mediaID, oldID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("saved document receipt changed for media %d", mediaID))
}

// FinishWallVideoRepair меняет привязку только после подтверждения фактического вложения на стене.
func (r *MediaRepository) FinishWallVideoRepair(ctx context.Context, mediaID int64, previous, reservation, replacement string) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE media
		SET vk_attachment_id = $4::text, vk_upload_pending = FALSE, vk_video_reservation = '',
		    vk_playback_confirmation = NULL,
		    uploaded_at = CASE WHEN vk_attachment_id = $4::text THEN uploaded_at ELSE NOW() END,
		    error_message = NULL
		WHERE id = $1 AND vk_attachment_type = 'video' AND status = 'completed'
		  AND vk_attachment_id = $2 AND vk_video_reservation = $3
		  AND vk_upload_pending = ($3 <> '')`, mediaID, previous, reservation, replacement)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save verified wall video for media %d", mediaID))
}
