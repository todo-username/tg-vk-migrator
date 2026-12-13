package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
)

type PostRepository struct {
	db *sql.DB
}

func NewPostRepository(db *sql.DB) *PostRepository {
	return &PostRepository{db: db}
}

// COALESCE нужен, поскольку Scan в string и int64 не принимает NULL.
const postColumns = `
	id, telegram_channel_id, telegram_message_id, grouped_id, vk_group_id, carousel,
	COALESCE(vk_post_id, 0), COALESCE(text, ''), COALESCE(media_type, ''),
	COALESCE(media_count, 0), COALESCE(has_poll, FALSE), COALESCE(poll_data, ''), vk_poll_attachment,
	created_at, status, COALESCE(error_message, ''), COALESCE(retry_count, 0), retry_after, telegram_reply_targets, telegram_preview_url, COALESCE(comment_mode, '')
`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanPost(row rowScanner) (*domain.Post, error) {
	post := &domain.Post{}
	var pollData string
	var replyTargets []byte
	err := row.Scan(
		&post.ID,
		&post.TelegramChannelID,
		&post.TelegramMessageID,
		&post.GroupedID,
		&post.VKGroupID,
		&post.Carousel,
		&post.VKPostID,
		&post.Text,
		&post.MediaType,
		&post.MediaCount,
		&post.HasPoll,
		&pollData,
		&post.VKPollAttachment,
		&post.CreatedAt,
		&post.Status,
		&post.ErrorMessage,
		&post.RetryCount,
		&post.RetryAfter,
		&replyTargets,
		&post.PreviewURL,
		&post.CommentMode,
	)
	if err != nil {
		return nil, err
	}

	if pollData != "" {
		post.Poll = &domain.Poll{}
		if err := json.Unmarshal([]byte(pollData), post.Poll); err != nil {
			return nil, fmt.Errorf("post %d: invalid poll_data: %w", post.ID, err)
		}
	}

	if len(replyTargets) != 0 {
		if err := json.Unmarshal(replyTargets, &post.ReplyTargets); err != nil {
			return nil, fmt.Errorf("post %d: invalid telegram_reply_targets: %w", post.ID, err)
		}
	}

	return post, nil
}

func (r *PostRepository) GetByTelegramMessage(ctx context.Context, channelID, groupID int64, messageID int) (*domain.Post, error) {
	return scanPost(r.db.QueryRowContext(ctx, `SELECT `+postColumns+` FROM posts
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_message_id = $3`, channelID, groupID, messageID))
}

type PostCommentCheck struct {
	domain.Post
	ReplyCount     int
	LastReplyID    int
	HasPending     bool
	RepliesChecked bool
	NeedsFullRead  bool
}

func (r *PostRepository) GetPostsForCommentCheck(ctx context.Context, channelID, groupID int64, limit int) ([]PostCommentCheck, error) {
	rows, err := r.db.QueryContext(ctx, `
		WITH latest AS (
			SELECT id FROM posts
			WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND status <> 'skipped'
			  AND comment_mode IS DISTINCT FROM 'none'
			ORDER BY telegram_message_id DESC LIMIT 1
		)
		SELECT p.id, p.telegram_channel_id, p.telegram_message_id, p.grouped_id, p.vk_group_id, p.vk_post_id,
		       p.comments_reply_count, p.comments_last_reply_id, p.comments_replies_checked,
		       (p.comments_read_at IS NULL OR p.comments_read_at <= NOW() - INTERVAL '5 minutes'),
		       retry.has_pending, COALESCE(p.comment_mode, 'all')
		FROM posts p
		CROSS JOIN LATERAL (
			SELECT EXISTS (SELECT 1 FROM comments c WHERE c.post_id = p.id
			               AND c.status <> 'completed' AND (c.retry_after IS NULL OR c.retry_after <= NOW())) AS has_pending
		) retry
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2 AND p.status = 'completed' AND p.vk_post_id > 0
		  AND p.comment_mode IS DISTINCT FROM 'none'
		  AND (p.comments_checked_at IS NULL OR p.comments_checked_at <= NOW() - INTERVAL '15 seconds')
		  AND (p.id = (SELECT id FROM latest) OR retry.has_pending OR NOT EXISTS (
		       SELECT 1 FROM posts queued
		       WHERE queued.telegram_channel_id = $1 AND queued.vk_group_id = $2
		         AND queued.status NOT IN ('completed', 'skipped')
		  ))
		ORDER BY (p.id = (SELECT id FROM latest)) DESC NULLS LAST, p.comments_checked_at ASC NULLS FIRST, p.id DESC
		LIMIT $3`, channelID, groupID, limit)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	var posts []PostCommentCheck
	for rows.Next() {
		var post PostCommentCheck
		err := rows.Scan(&post.ID, &post.TelegramChannelID, &post.TelegramMessageID, &post.GroupedID,
			&post.VKGroupID, &post.VKPostID, &post.ReplyCount, &post.LastReplyID, &post.RepliesChecked, &post.NeedsFullRead, &post.HasPending, &post.CommentMode)
		if err != nil {
			return nil, err
		}
		posts = append(posts, post)
	}

	return posts, rows.Err()
}

func (r *PostRepository) RecordCommentCheck(ctx context.Context, postID int64, replyCount, lastReplyID int, repliesChecked, repliesRead bool) error {
	_, err := r.db.ExecContext(ctx, `UPDATE posts SET comments_checked_at = NOW(),
		comments_reply_count = $2, comments_last_reply_id = $3, comments_replies_checked = $4,
		comments_read_at = CASE WHEN $5 THEN NOW() ELSE comments_read_at END WHERE id = $1`,
		postID, replyCount, lastReplyID, repliesChecked, repliesRead)

	return err
}

// CreateWithMedia сохраняет пост и все его вложения перед продвижением контрольной точки истории.
func (r *PostRepository) CreateWithMedia(ctx context.Context, post *domain.Post, media []*domain.Media) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := createPost(ctx, tx, post); err != nil {
		return err
	}

	for _, item := range media {
		item.PostID = post.ID
		if err := createMedia(ctx, tx, item); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func createPost(ctx context.Context, db commentQueries, post *domain.Post) error {
	var pollData sql.NullString
	if post.Poll != nil {
		data, err := json.Marshal(post.Poll)
		if err != nil {
			return fmt.Errorf("failed to encode poll: %w", err)
		}

		pollData = sql.NullString{String: string(data), Valid: true}
	}

	replyTargets := []byte("[]")
	if len(post.ReplyTargets) > 0 {
		var err error
		replyTargets, err = json.Marshal(post.ReplyTargets)
		if err != nil {
			return fmt.Errorf("encode Telegram reply targets: %w", err)
		}
	}

	query := `
		INSERT INTO posts (
			telegram_channel_id, telegram_message_id, grouped_id, vk_group_id, carousel,
			text, media_type, media_count, has_poll, poll_data, created_at, status, telegram_reply_targets, telegram_preview_url
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (telegram_channel_id, vk_group_id, telegram_message_id) DO UPDATE
		SET text = EXCLUDED.text,
		    carousel = EXCLUDED.carousel,
		    media_type = EXCLUDED.media_type,
		    media_count = EXCLUDED.media_count,
		    has_poll = EXCLUDED.has_poll,
		    poll_data = EXCLUDED.poll_data,
		    telegram_reply_targets = EXCLUDED.telegram_reply_targets,
		    telegram_preview_url = EXCLUDED.telegram_preview_url,
		    status = CASE WHEN COALESCE(posts.text, '') = '' AND COALESCE(posts.media_count, 0) = 0
		                   AND posts.poll_data IS NULL AND EXCLUDED.status = 'pending' THEN 'pending' ELSE posts.status END,
		    retry_after = CASE WHEN COALESCE(posts.text, '') = '' AND COALESCE(posts.media_count, 0) = 0
		                        AND posts.poll_data IS NULL AND EXCLUDED.status = 'pending' THEN NULL ELSE posts.retry_after END
		WHERE COALESCE(posts.vk_post_id, 0) = 0 AND posts.status NOT IN ('processing', 'skipped')
		  AND NOT posts.vk_publication_pending
		  AND (posts.poll_data IS NOT DISTINCT FROM EXCLUDED.poll_data
		       OR (posts.vk_poll_attachment = '' AND NOT posts.vk_poll_pending))
		  AND (posts.text, posts.carousel, posts.media_type, posts.media_count, posts.has_poll, posts.poll_data, posts.telegram_reply_targets, posts.telegram_preview_url)
		      IS DISTINCT FROM (EXCLUDED.text, EXCLUDED.carousel, EXCLUDED.media_type, EXCLUDED.media_count, EXCLUDED.has_poll, EXCLUDED.poll_data, EXCLUDED.telegram_reply_targets, EXCLUDED.telegram_preview_url)
		RETURNING id
	`

	err := db.QueryRowContext(ctx, query,
		post.TelegramChannelID,
		post.TelegramMessageID,
		post.GroupedID,
		post.VKGroupID,
		post.Carousel,
		post.Text,
		post.MediaType,
		post.MediaCount,
		post.HasPoll,
		pollData,
		post.CreatedAt,
		post.Status,
		replyTargets,
		post.PreviewURL,
	).Scan(&post.ID)
	if err == sql.ErrNoRows {
		return db.QueryRowContext(ctx,
			"SELECT id FROM posts WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND telegram_message_id = $3",
			post.TelegramChannelID, post.VKGroupID, post.TelegramMessageID,
		).Scan(&post.ID)
	}

	return err
}

// GetNextPost возвращает и посты с исчерпанными попытками, чтобы следующие их не обогнали.
func (r *PostRepository) GetNextPost(ctx context.Context, channelID, groupID int64) (*domain.Post, error) {
	post, err := scanPost(r.db.QueryRowContext(ctx, `SELECT `+postColumns+`
		FROM posts p
		WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND status <> 'skipped'
		  AND (status <> 'completed' OR (comment_mode IS DISTINCT FROM 'none' AND EXISTS (
		       SELECT 1 FROM comments c WHERE c.post_id = p.id AND c.status <> 'completed')))
		ORDER BY p.created_at, p.telegram_message_id, p.id
		LIMIT 1`, channelID, groupID))
	if err == sql.ErrNoRows {
		return nil, nil
	}

	return post, err
}

// StartMigration закрепляет режим в той же операции, которая захватывает публикацию.
func (r *PostRepository) StartMigration(ctx context.Context, post *domain.Post, mode domain.CommentMode) error {
	if !mode.Valid() {
		return fmt.Errorf("invalid comment mode %q", mode)
	}

	err := r.db.QueryRowContext(ctx, `
		UPDATE posts p SET status = 'processing', comment_mode = COALESCE(p.comment_mode, $2)
		WHERE p.id = $1 AND p.status NOT IN ('processing', 'skipped') AND NOT p.vk_publication_pending
		  AND (p.status <> 'completed' OR (p.comment_mode IS DISTINCT FROM 'none' AND EXISTS (
		       SELECT 1 FROM comments c WHERE c.post_id = p.id AND c.status <> 'completed')))
		RETURNING comment_mode`, post.ID, mode).Scan(&post.CommentMode)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("post %d is no longer available for processing or has an unresolved VK publication", post.ID)
	}

	return err
}

// MarkProcessing переводит пост в processing с прежним режимом для незакреплённых записей.
func (r *PostRepository) MarkProcessing(ctx context.Context, postID int64) error {
	return r.StartMigration(ctx, &domain.Post{ID: postID}, domain.CommentModeAll)
}

func (r *PostRepository) MarkFailed(ctx context.Context, postID int64, errorMsg string, retryAfter *time.Time) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE posts
		SET status = 'failed', error_message = $1, retry_count = COALESCE(retry_count, 0) + 1, retry_after = $3
		WHERE id = $2
	`, errorMsg, postID, retryAfter)

	return err
}

// HasOversizedMedia проверяет подтверждённый отказ по размеру, сохраняя состояние загрузок.
func (r *PostRepository) HasOversizedMedia(ctx context.Context, postID int64) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM media WHERE post_id = $1 AND status = $2)`,
		postID, domain.StatusUploadTooLarge).Scan(&exists)

	return exists, err
}

func (r *PostRepository) MarkUploadBlocked(ctx context.Context, postID int64, reason string) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE posts SET status = 'failed', error_message = $2 WHERE id = $1 AND status = 'processing'`, postID, reason)

	return err
}

func (r *PostRepository) BeginPostPublication(ctx context.Context, postID int64) (string, error) {
	var guid string
	err := r.db.QueryRowContext(ctx, `
		UPDATE posts SET vk_publication_pending = TRUE
		WHERE id = $1 AND status = 'processing' AND COALESCE(vk_post_id, 0) = 0 AND NOT vk_publication_pending
		RETURNING COALESCE(replace(vk_publication_guid::text, '-', ''), 'tg' || to_hex(id) || '_' || to_hex(vk_group_id))`,
		postID).Scan(&guid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("post %d already has a VK ID or unresolved publication, or is no longer processing", postID)
	}

	return guid, err
}

func (r *PostRepository) CancelPostPublication(ctx context.Context, postID int64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE posts SET vk_publication_pending = FALSE WHERE id = $1", postID)

	return err
}

func (r *PostRepository) MarkPublished(ctx context.Context, postID, vkPostID int64, edit *domain.PostLinkEdit) error {
	data, err := linkEditJSON(edit)
	if err != nil {
		return err
	}

	var savedID int64
	err = r.db.QueryRowContext(ctx, `
		WITH published AS (
			UPDATE posts SET vk_post_id = $2, vk_publication_pending = FALSE WHERE id = $1 RETURNING id
		), queued AS (
			INSERT INTO post_link_edits (post_id, vk_comment_id, payload)
			SELECT id, 0, $3::jsonb FROM published WHERE $3::jsonb IS NOT NULL
			ON CONFLICT (post_id, vk_comment_id) DO NOTHING
		)
		SELECT id FROM published`, postID, vkPostID, data).Scan(&savedID)

	return err
}

func (r *PostRepository) MarkSkipped(ctx context.Context, postID int64) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE posts SET status = 'skipped', error_message = NULL, retry_after = NULL
		WHERE id = $1 AND status = 'processing' AND COALESCE(vk_post_id, 0) = 0 AND NOT vk_publication_pending`, postID)

	return requirePublicationUpdate(result, err, "empty post lost its processing state")
}

func (r *PostRepository) MarkCompleted(ctx context.Context, postID int64, vkPostID int64) error {
	query := `
		UPDATE posts
		SET status = 'completed', vk_post_id = $1, migrated_at = COALESCE(migrated_at, NOW()),
		    error_message = NULL, retry_after = NULL
		WHERE id = $2
	`

	_, err := r.db.ExecContext(ctx, query, vkPostID, postID)

	return err
}

// ResetProcessing возвращает в очередь посты, зависшие в processing после падения процесса.
func (r *PostRepository) ResetProcessing(ctx context.Context) (int64, error) {
	res, err := r.db.ExecContext(ctx,
		`UPDATE posts SET status = 'pending' WHERE status = 'processing'`)
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}

// MaxMessageID возвращает ноль до завершения первого обхода истории для пары каналов.
func (r *PostRepository) MaxMessageID(ctx context.Context, channelID, groupID int64) (int, error) {
	var maxID int
	err := r.db.QueryRowContext(ctx, `
		SELECT CASE WHEN EXISTS (
			SELECT 1 FROM post_import_pairs WHERE telegram_channel_id = $1 AND vk_group_id = $2 AND text_format_version = 1
		) THEN GREATEST(
			COALESCE((SELECT MAX(telegram_message_id) FROM posts WHERE telegram_channel_id = $1 AND vk_group_id = $2), 0),
			COALESCE((SELECT MAX(m.telegram_message_id) FROM media m
			          JOIN posts p ON p.id = m.post_id WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2), 0)
		) ELSE 0 END
	`, channelID, groupID).Scan(&maxID)

	return maxID, err
}

func (r *PostRepository) MarkHistoryScanned(ctx context.Context, channelID, groupID int64) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO post_import_pairs (telegram_channel_id, vk_group_id, text_format_version)
		VALUES ($1, $2, 1)
		ON CONFLICT (telegram_channel_id, vk_group_id) DO UPDATE SET text_format_version = EXCLUDED.text_format_version
		WHERE post_import_pairs.text_format_version < EXCLUDED.text_format_version`, channelID, groupID)

	return err
}

func (r *PostRepository) GetStats(ctx context.Context, channelID, groupID int64) (map[string]int, error) {
	query := `
		SELECT status, COUNT(*)
		FROM posts
		WHERE telegram_channel_id = $1 AND vk_group_id = $2
		GROUP BY status
		UNION ALL
		SELECT 'excluded_media', COUNT(*)
		FROM media m JOIN posts p ON p.id = m.post_id
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2
		  AND m.exclusion_reason <> '' AND m.restored_at IS NULL
	`

	rows, err := r.db.QueryContext(ctx, query, channelID, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	stats := make(map[string]int)
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		stats[status] = count
	}

	return stats, rows.Err()
}

func (r *PostRepository) FindPublishedVKPost(ctx context.Context, mapping domain.ChannelMapping, messageID int) (int64, error) {
	var postID int64
	err := r.db.QueryRowContext(ctx, `
		SELECT p.vk_post_id
		FROM posts p
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2 AND p.vk_post_id > 0
		  AND (p.telegram_message_id = $3 OR EXISTS (
			SELECT 1 FROM media m WHERE m.post_id = p.id AND m.telegram_message_id = $3
		  ))
		ORDER BY (p.telegram_message_id = $3) DESC, p.id
		LIMIT 1`, mapping.TelegramChannelID, mapping.VKGroupID, messageID).Scan(&postID)
	if err == sql.ErrNoRows {
		return 0, nil
	}

	return postID, err
}
