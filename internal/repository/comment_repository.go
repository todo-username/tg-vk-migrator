package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
)

type CommentRepository struct {
	db   commentQueries
	pool *sql.DB
}

func (r *CommentRepository) DB() *sql.DB {
	return r.pool
}

// CommentRepositoryInterface defines the interface for comment repository operations.
// This is defined as a type alias to the concrete type for ease of use in tests and mocks.
type CommentRepositoryInterface interface {
	DB() *sql.DB
	LockPost(ctx context.Context, postID int64) (CommentRepositoryInterface, func(), error)
	GetPublishedCommentWithAttachment(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error)
	FindCommentParent(ctx context.Context, postID int64, messageID int) (int64, bool, bool, error)
	SaveVKCommentIDs(ctx context.Context, commentID int64, vkCommentIDs []int64) error
	SaveAttachment(ctx context.Context, commentID int64, attachment string) error
	MarkCompleted(ctx context.Context, commentID, vkCommentID int64, edit *domain.PostLinkEdit, vkCommentIDs []int64) error
	MarkFailed(ctx context.Context, commentID int64, errorMsg string, retryAfter *time.Time) error
	ExistingAlbumComment(ctx context.Context, postID int64, memberIDs []int) (canonical int, split bool, err error)
	GetPendingByPostID(ctx context.Context, postID int64) ([]*domain.Comment, error)
	GetAllByPostID(ctx context.Context, postID int64) ([]*domain.Comment, error)
	Create(ctx context.Context, comment *domain.Comment) error
	SaveRoundVideoRepair(ctx context.Context, comment *domain.Comment, attachment, text, oldLink string) error
}

type commentQueries interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func NewCommentRepository(db *sql.DB) *CommentRepository {
	return &CommentRepository{db: db, pool: db}
}

func (r *CommentRepository) Create(ctx context.Context, comment *domain.Comment) error {
	album := []byte("[]")
	if len(comment.TelegramAlbumIDs) > 0 {
		var err error
		album, err = json.Marshal(comment.TelegramAlbumIDs)
		if err != nil {
			return err
		}
	}

	_, err := r.db.ExecContext(ctx, `
		WITH stored AS (
			INSERT INTO comments (
				post_id, telegram_message_id, text, created_at, status, telegram_media_thread_id,
				telegram_reply_to_id, telegram_album_ids
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb)
			ON CONFLICT (post_id, telegram_message_id) DO UPDATE
			SET text = EXCLUDED.text, telegram_media_thread_id = EXCLUDED.telegram_media_thread_id,
			    telegram_reply_to_id = EXCLUDED.telegram_reply_to_id,
			    vk_attachment = CASE WHEN comments.telegram_album_ids <> EXCLUDED.telegram_album_ids
			                        THEN '' ELSE comments.vk_attachment END,
			    telegram_album_ids = EXCLUDED.telegram_album_ids
			WHERE comments.status <> 'completed'
			  AND (comments.text, comments.telegram_media_thread_id, comments.telegram_reply_to_id, comments.telegram_album_ids)
			      IS DISTINCT FROM (EXCLUDED.text, EXCLUDED.telegram_media_thread_id, EXCLUDED.telegram_reply_to_id, EXCLUDED.telegram_album_ids)
			RETURNING post_id, telegram_message_id, telegram_album_ids
		)
		DELETE FROM comments old USING stored
		WHERE old.post_id = stored.post_id AND old.telegram_message_id <> stored.telegram_message_id
		  AND old.status <> 'completed' AND stored.telegram_album_ids @> jsonb_build_array(old.telegram_message_id)`,
		comment.PostID, comment.TelegramMessageID, comment.Text, comment.CreatedAt, comment.Status,
		comment.TelegramMediaThreadID, comment.TelegramReplyToID, album)
	return err
}

// ExistingAlbumComment protects already published items from regrouping.
func (r *CommentRepository) ExistingAlbumComment(ctx context.Context, postID int64, memberIDs []int) (canonical int, split bool, err error) {
	album, err := json.Marshal(memberIDs)
	if err != nil {
		return 0, false, err
	}
	err = r.db.QueryRowContext(ctx, `
		SELECT telegram_message_id, telegram_album_ids = '[]'::jsonb
		FROM comments
		WHERE post_id = $1 AND status = 'completed'
		  AND ($2::jsonb @> jsonb_build_array(telegram_message_id) OR EXISTS (
		        SELECT 1 FROM jsonb_array_elements_text($2::jsonb) AS member(id)
		        WHERE telegram_album_ids @> jsonb_build_array(member.id::int)
		  ))
		ORDER BY (telegram_album_ids = '[]'::jsonb) DESC, telegram_message_id
		LIMIT 1`, postID, album).Scan(&canonical, &split)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	return canonical, split, err
}

func (r *CommentRepository) GetPendingByPostID(ctx context.Context, postID int64) ([]*domain.Comment, error) {
	return r.getCommentsByPostID(ctx, postID, true)
}

func (r *CommentRepository) GetAllByPostID(ctx context.Context, postID int64) ([]*domain.Comment, error) {
	return r.getCommentsByPostID(ctx, postID, false)
}

func (r *CommentRepository) getCommentsByPostID(ctx context.Context, postID int64, excludeCompleted bool) ([]*domain.Comment, error) {
	statusFilter := "WHERE post_id = $1"
	if excludeCompleted {
		statusFilter += " AND status <> 'completed'"
	}
	query := `
		SELECT id, post_id, telegram_message_id, COALESCE(vk_comment_id, 0),
			   text, status, COALESCE(error_message, ''), COALESCE(retry_count, 0),
			   COALESCE(NULLIF(telegram_media_thread_id, 0), telegram_photo_thread_id), vk_attachment,
			   telegram_reply_to_id, retry_after, telegram_album_ids, vk_comment_ids, created_at
		FROM comments
		` + statusFilter + `
		ORDER BY created_at, telegram_message_id, id
	`

	rows, err := r.db.QueryContext(ctx, query, postID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var comments []*domain.Comment
	for rows.Next() {
		comment := &domain.Comment{}
		var album, vkCommentIDs []byte
		err := rows.Scan(
			&comment.ID,
			&comment.PostID,
			&comment.TelegramMessageID,
			&comment.VKCommentID,
			&comment.Text,
			&comment.Status,
			&comment.ErrorMessage,
			&comment.RetryCount,
			&comment.TelegramMediaThreadID,
			&comment.VKAttachment,
			&comment.TelegramReplyToID,
			&comment.RetryAfter,
			&album,
			&vkCommentIDs,
			&comment.CreatedAt,
		)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(album, &comment.TelegramAlbumIDs); err != nil {
			return nil, fmt.Errorf("read album for comment %d: %w", comment.ID, err)
		}
		if err := json.Unmarshal(vkCommentIDs, &comment.VKCommentIDs); err != nil {
			return nil, fmt.Errorf("read vk_comment_ids for comment %d: %w", comment.ID, err)
		}
		comments = append(comments, comment)
	}

	return comments, rows.Err()
}

func (r *CommentRepository) SaveAttachment(ctx context.Context, commentID int64, attachment string) error {
	_, err := r.db.ExecContext(ctx, "UPDATE comments SET vk_attachment = $1 WHERE id = $2", attachment, commentID)
	return err
}

// FindCommentParent also recognizes deliberately skipped comments without a VK ID.
// For multi-part parents it returns the last saved VK comment ID by save order;
// falls back to legacy single vk_comment_id when there is no multi-part array.
func (r *CommentRepository) FindCommentParent(ctx context.Context, postID int64, messageID int) (int64, bool, bool, error) {
	var vkID int64
	var complete bool
	err := r.db.QueryRowContext(ctx, `
		SELECT COALESCE(
			CASE WHEN telegram_message_id = $2
				THEN CASE WHEN jsonb_array_length(COALESCE(vk_comment_ids, '[]'::jsonb)) > 0
					THEN (vk_comment_ids->(jsonb_array_length(COALESCE(vk_comment_ids, '[]'::jsonb)) - 1))::bigint
					ELSE vk_comment_id END
			ELSE CASE WHEN jsonb_array_length(COALESCE(vk_comment_ids, '[]'::jsonb)) > 0 AND telegram_album_ids @> jsonb_build_array($2::int)
				THEN (vk_comment_ids->(jsonb_array_length(COALESCE(vk_comment_ids, '[]'::jsonb)) - 1))::bigint
				ELSE vk_comment_id END END, 0),
			   COALESCE(
			       CASE WHEN telegram_message_id = $2 AND jsonb_array_length(COALESCE(vk_comment_ids, '[]'::jsonb)) > 0 THEN true
			       WHEN telegram_album_ids @> jsonb_build_array($2::int) AND jsonb_array_length(COALESCE(vk_comment_ids, '[]'::jsonb)) > 0 THEN true
			       ELSE false END, false)
		FROM comments
		WHERE post_id = $1 AND status = 'completed'
		  AND (telegram_message_id = $2 OR telegram_album_ids @> jsonb_build_array($2::int))
		ORDER BY (telegram_message_id = $2) DESC, id
		LIMIT 1`,
		postID, messageID).Scan(&vkID, &complete)
	if err == sql.ErrNoRows {
		return 0, false, false, nil
	}
	return vkID, err == nil, complete, err
}

func (r *CommentRepository) GetPublishedCommentWithAttachment(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error) {
	var id int64
	var vkCommentID int64
	var text string
	var vkAttachment string
	var vkCommentIDsJSON []byte

	err := r.db.QueryRowContext(ctx, `
		SELECT id, vk_comment_id, text, vk_attachment, vk_comment_ids FROM comments
		WHERE post_id = $1 AND telegram_message_id = $2 AND status = 'completed'
		  AND vk_comment_id > 0 AND vk_attachment LIKE $3`, postID, messageID, "%"+attachmentType+"%").
		Scan(&id, &vkCommentID, &text, &vkAttachment, &vkCommentIDsJSON)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var vkCommentIDs []int64
	if len(vkCommentIDsJSON) > 0 {
		if err := json.Unmarshal(vkCommentIDsJSON, &vkCommentIDs); err != nil {
			return nil, fmt.Errorf("unmarshal vk_comment_ids: %w", err)
		}
	}
	// Backward compatibility: if vk_comment_ids is empty, use vk_comment_id
	if len(vkCommentIDs) == 0 && vkCommentID > 0 {
		vkCommentIDs = []int64{vkCommentID}
	}

	return &domain.Comment{
		ID:           id,
		VKCommentID:  vkCommentID,
		Text:         text,
		VKAttachment: vkAttachment,
		VKCommentIDs: vkCommentIDs,
	}, nil
}

// LockPost serializes comment publishing for a post across workers and backfill commands.
func (r *CommentRepository) LockPost(ctx context.Context, postID int64) (CommentRepositoryInterface, func(), error) {
	conn, err := r.pool.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	unlock := func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", -postID); err != nil {
			// Log warning but don't mark connection as bad - lock failure is not a connection error
			// The lock may not have been held or there was a timeout, but the connection is still healthy
			if log, ok := r.db.(interface{ Warn(string, ...interface{}) }); ok {
				log.Warn("Failed to release advisory lock", "post_id", -postID, "error", err)
			}
		}
		conn.Close()
	}
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", -postID); err != nil {
		unlock()
		return nil, nil, err
	}
	return &CommentRepository{db: conn, pool: r.pool}, unlock, nil
}

// SaveVKCommentIDs stores all VK comment IDs for a batched comment.
func (r *CommentRepository) SaveVKCommentIDs(ctx context.Context, commentID int64, vkCommentIDs []int64) error {
	ids, err := json.Marshal(vkCommentIDs)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, `
		UPDATE comments SET vk_comment_ids = $1 WHERE id = $2`,
		string(ids), commentID)
	return err
}

func (r *CommentRepository) MarkCompleted(ctx context.Context, commentID, vkCommentID int64, edit *domain.PostLinkEdit, vkCommentIDs []int64) error {
	data, err := linkEditJSON(edit)
	if err != nil {
		return err
	}
	// Store all VK comment IDs if provided
	if len(vkCommentIDs) > 0 {
		ids, err := json.Marshal(vkCommentIDs)
		if err != nil {
			return err
		}
		_, err = r.db.ExecContext(ctx, `
			WITH published AS (
				UPDATE comments
				SET status = 'completed', vk_comment_id = $1, migrated_at = NOW(), error_message = NULL, retry_after = NULL,
				    vk_video_recovery_checked = TRUE, vk_comment_ids = $2::jsonb
				WHERE id = $3 RETURNING post_id
			)
			INSERT INTO post_link_edits (post_id, vk_comment_id, payload)
			SELECT post_id, $1, $4::jsonb FROM published WHERE $4::jsonb IS NOT NULL
			ON CONFLICT (post_id, vk_comment_id) DO NOTHING`, vkCommentID, string(ids), commentID, data)
		return err
	}
	_, err = r.db.ExecContext(ctx, `
		WITH published AS (
			UPDATE comments
			SET status = 'completed', vk_comment_id = $1, migrated_at = NOW(), error_message = NULL, retry_after = NULL,
			    vk_video_recovery_checked = TRUE
			WHERE id = $2 RETURNING post_id
		)
		INSERT INTO post_link_edits (post_id, vk_comment_id, payload)
		SELECT post_id, $1, $3::jsonb FROM published WHERE $3::jsonb IS NOT NULL
		ON CONFLICT (post_id, vk_comment_id) DO NOTHING`, vkCommentID, commentID, data)
	return err
}

func (r *CommentRepository) MarkFailed(ctx context.Context, commentID int64, errorMsg string, retryAfter *time.Time) error {
	query := `
		UPDATE comments
		SET status = 'failed', error_message = $1, retry_count = COALESCE(retry_count, 0) + 1, retry_after = $3
		WHERE id = $2
	`
	_, err := r.db.ExecContext(ctx, query, errorMsg, commentID, retryAfter)
	return err
}

// SaveRoundVideoRepair updates queued link edits as well as the comment, so a
// later cross-post link update cannot restore the video fallback.
func (r *CommentRepository) SaveRoundVideoRepair(ctx context.Context, comment *domain.Comment, attachment, text, oldLink string) error {
	_, err := r.db.ExecContext(ctx, `
		WITH repaired AS (
			UPDATE comments SET vk_attachment = $2 WHERE id = $1
			RETURNING post_id, vk_comment_id
		)
		UPDATE post_link_edits e SET payload = payload || jsonb_build_object(
			'Attachments', jsonb_build_array($2::text),
			'VideoAttachments', NULL::jsonb,
			'SentText', $3::text,
			'OriginalText', CASE
				WHEN right(payload->>'OriginalText', char_length($4)) = $4
				THEN rtrim(left(payload->>'OriginalText', -char_length($4)), chr(10))
				ELSE payload->>'OriginalText'
			END)
		FROM repaired r WHERE e.post_id = r.post_id AND e.vk_comment_id = r.vk_comment_id`,
		comment.ID, attachment, text, oldLink)
	return err
}
