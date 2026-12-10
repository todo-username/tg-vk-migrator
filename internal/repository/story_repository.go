package repository

import (
	"context"
	"database/sql"
	"fmt"
)

type StoryRepository struct {
	db *sql.DB
}

func NewStoryRepository(db *sql.DB) *StoryRepository {
	return &StoryRepository{db: db}
}

// Claim временно резервирует неопубликованную сторис для загрузки и сохранения.
func (r *StoryRepository) Claim(ctx context.Context, channelID, groupID int64, storyID int) (string, bool, error) {
	var uploadResult string
	var uploadPending bool

	err := r.db.QueryRowContext(ctx, `
		INSERT INTO stories (telegram_channel_id, vk_group_id, telegram_story_id, next_attempt_at)
		VALUES ($1, $2, $3, NOW() + INTERVAL '10 minutes')
		ON CONFLICT (telegram_channel_id, vk_group_id, telegram_story_id) DO UPDATE
		SET next_attempt_at = EXCLUDED.next_attempt_at
		WHERE stories.vk_story_id IS NULL AND stories.next_attempt_at <= NOW()
		RETURNING upload_result, vk_upload_pending
	`, channelID, groupID, storyID).Scan(&uploadResult, &uploadPending)
	if err == sql.ErrNoRows {
		return "", false, nil
	}

	if err == nil && uploadPending {
		return "", false, fmt.Errorf("story %d has an %w", storyID, ErrVKUploadPending)
	}

	return uploadResult, err == nil, err
}

func (r *StoryRepository) PublishedID(ctx context.Context, channelID, groupID int64, storyID int) (int64, error) {
	var vkStoryID int64
	err := r.db.QueryRowContext(ctx, `
		SELECT COALESCE(vk_story_id, 0) FROM stories
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3
	`, channelID, groupID, storyID).Scan(&vkStoryID)

	return vkStoryID, err
}

func (r *StoryRepository) BeginStoryUpload(ctx context.Context, channelID, groupID int64, storyID int) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE stories SET vk_upload_pending = TRUE
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3
		  AND vk_story_id IS NULL AND upload_result = '' AND NOT vk_upload_pending`, channelID, groupID, storyID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("story %d has an unresolved VK upload or is no longer available for upload", storyID))
}

func (r *StoryRepository) CancelStoryUpload(ctx context.Context, channelID, groupID int64, storyID int) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE stories SET vk_upload_pending = FALSE
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3`, channelID, groupID, storyID)

	return err
}

func (r *StoryRepository) SaveUpload(ctx context.Context, channelID, groupID int64, storyID int, uploadResult string) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE stories SET upload_result = $4, vk_upload_pending = FALSE
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3
	`, channelID, groupID, storyID, uploadResult)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save VK upload for missing story %d", storyID))
}

func (r *StoryRepository) BeginStoryPublication(ctx context.Context, channelID, groupID int64, storyID int) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE stories SET vk_publication_pending = TRUE
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3
		  AND vk_story_id IS NULL AND NOT vk_publication_pending`, channelID, groupID, storyID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("story %d has an unresolved VK publication, is published or is missing", storyID))
}

func (r *StoryRepository) CancelStoryPublication(ctx context.Context, channelID, groupID int64, storyID int) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE stories SET vk_publication_pending = FALSE
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3`, channelID, groupID, storyID)

	return err
}

func (r *StoryRepository) MarkPublished(ctx context.Context, channelID, groupID int64, storyID int, vkStoryID int64) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE stories SET vk_story_id = $4, upload_result = '', vk_publication_pending = FALSE
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3
	`, channelID, groupID, storyID, vkStoryID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save VK ID for missing story %d", storyID))
}

func (r *StoryRepository) ScheduleRetry(ctx context.Context, channelID, groupID int64, storyID int) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE stories SET next_attempt_at = NOW() + INTERVAL '1 minute'
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3 AND vk_story_id IS NULL
	`, channelID, groupID, storyID)

	return err
}
