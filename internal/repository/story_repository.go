package repository

import (
	"context"
	"database/sql"
)

type StoryRepository struct {
	db *sql.DB
}

func NewStoryRepository(db *sql.DB) *StoryRepository {
	return &StoryRepository{db: db}
}

// Claim reserves an unpublished story long enough to perform a bounded upload and save.
func (r *StoryRepository) Claim(ctx context.Context, channelID, groupID int64, storyID int) (string, bool, error) {
	var uploadResult string
	err := r.db.QueryRowContext(ctx, `
		INSERT INTO stories (telegram_channel_id, vk_group_id, telegram_story_id, next_attempt_at)
		VALUES ($1, $2, $3, NOW() + INTERVAL '10 minutes')
		ON CONFLICT (telegram_channel_id, vk_group_id, telegram_story_id) DO UPDATE
		SET next_attempt_at = EXCLUDED.next_attempt_at
		WHERE stories.vk_story_id IS NULL AND stories.next_attempt_at <= NOW()
		RETURNING upload_result
	`, channelID, groupID, storyID).Scan(&uploadResult)
	if err == sql.ErrNoRows {
		return "", false, nil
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

func (r *StoryRepository) SaveUpload(ctx context.Context, channelID, groupID int64, storyID int, uploadResult string) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE stories SET upload_result = $4
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3
	`, channelID, groupID, storyID, uploadResult)
	return err
}

func (r *StoryRepository) MarkPublished(ctx context.Context, channelID, groupID int64, storyID int, vkStoryID int64) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE stories SET vk_story_id = $4, upload_result = ''
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3
	`, channelID, groupID, storyID, vkStoryID)
	return err
}

func (r *StoryRepository) ScheduleRetry(ctx context.Context, channelID, groupID int64, storyID int) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE stories SET next_attempt_at = NOW() + INTERVAL '1 minute'
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_story_id = $3 AND vk_story_id IS NULL
	`, channelID, groupID, storyID)
	return err
}
