package repository

import (
	"context"
	"database/sql"

	"github.com/telegram-vk-migrator/internal/domain"
)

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
			   COALESCE(vk_attachment_type, ''), COALESCE(vk_attachment_id, ''), status, COALESCE(retry_count, 0)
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

func (r *MediaRepository) MarkUploaded(ctx context.Context, mediaID int64, vkAttachmentType, vkAttachmentID string) error {
	query := `
		UPDATE media
		SET status = 'completed',
		    vk_attachment_type = $1,
		    vk_attachment_id = $2,
		    uploaded_at = NOW(),
		    error_message = NULL
		WHERE id = $3
	`
	_, err := r.db.ExecContext(ctx, query, vkAttachmentType, vkAttachmentID, mediaID)
	return err
}
