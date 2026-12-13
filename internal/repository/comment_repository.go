package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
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

type CommentRepositoryInterface interface {
	DB() *sql.DB
	LockPost(ctx context.Context, postID int64) (CommentRepositoryInterface, func(), error)
	GetPublishedCommentWithAttachment(ctx context.Context, postID int64, messageID int, attachmentType string) (*domain.Comment, error)
	FindCommentParent(ctx context.Context, postID int64, messageID int) (int64, bool, bool, error)
	BeginCommentPublication(ctx context.Context, commentID int64) error
	CancelCommentPublication(ctx context.Context, commentID int64) error
	SaveAudioOnly(ctx context.Context, commentID int64, audioOnly bool) error
	SaveVKCommentIDs(ctx context.Context, commentID int64, vkCommentIDs []int64) error
	CheckCommentMediaUploads(ctx context.Context, commentID int64) error
	CommentMediaUpload(ctx context.Context, commentID int64, slot string) (string, error)
	BeginCommentMediaUpload(ctx context.Context, commentID int64, slot string) error
	CancelCommentMediaUpload(ctx context.Context, commentID int64, slot string) error
	SaveCommentVideoReservation(ctx context.Context, commentID int64, slot, video string) error
	SaveCommentRoundVideoReservation(ctx context.Context, commentID int64, slot, video string) error
	SaveCommentMediaUpload(ctx context.Context, commentID int64, slot, attachment string) error
	SaveCommentPhotoUpload(ctx context.Context, commentID int64, slot, attachment string, receipt domain.CommentPhotoReceipt) error
	CommentPhotoReceipts(ctx context.Context, commentID int64) (map[string]domain.CommentPhotoReceipt, error)
	SaveRepairAttachment(ctx context.Context, commentID int64, attachment string) error
	SaveAttachment(ctx context.Context, commentID int64, attachment string) error
	MarkCompleted(ctx context.Context, commentID, vkCommentID int64, edit *domain.PostLinkEdit, vkCommentIDs []int64) error
	MarkFailed(ctx context.Context, commentID int64, errorMsg string, retryAfter *time.Time) error
	MarkUploadTooLarge(ctx context.Context, commentID int64, reason string) error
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
		WITH discussion AS (
			SELECT EXISTS (SELECT 1 FROM posts WHERE id = $1 AND comment_mode = 'discussion') AS enabled
		), stored AS (
			INSERT INTO comments (
				post_id, telegram_message_id, text, created_at, status, telegram_media_thread_id,
				telegram_reply_to_id, telegram_album_ids, telegram_header, telegram_audio_only, telegram_reply_context, telegram_sender_channel_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12)
			ON CONFLICT (post_id, telegram_message_id) DO UPDATE
			SET text = EXCLUDED.text, telegram_media_thread_id = EXCLUDED.telegram_media_thread_id,
			    (telegram_reply_to_id, telegram_header, telegram_reply_context) = (
			        SELECT CASE WHEN keep_reply THEN comments.telegram_reply_to_id ELSE EXCLUDED.telegram_reply_to_id END,
			               CASE WHEN keep_reply THEN comments.telegram_header ELSE EXCLUDED.telegram_header END,
			               CASE WHEN keep_reply THEN comments.telegram_reply_context ELSE EXCLUDED.telegram_reply_context END
			        FROM (
			            SELECT enabled AND comments.telegram_reply_to_id > 0 AND EXCLUDED.telegram_reply_to_id = 0 AS keep_reply
			            FROM discussion
			        ) AS saved
			    ),
			    telegram_audio_only = EXCLUDED.telegram_audio_only,
			    telegram_sender_channel_id = EXCLUDED.telegram_sender_channel_id,
			    vk_attachment = CASE WHEN comments.telegram_album_ids <> EXCLUDED.telegram_album_ids
			                        THEN '' ELSE comments.vk_attachment END,
			    telegram_album_ids = EXCLUDED.telegram_album_ids
			WHERE comments.status <> 'completed' AND NOT comments.vk_publication_pending
			  AND comments.vk_media_uploads = '{}'::jsonb
			  AND COALESCE(comments.vk_comment_id, 0) = 0 AND comments.vk_comment_ids = '[]'::jsonb
			  AND (comments.text, comments.telegram_header, comments.telegram_media_thread_id, comments.telegram_reply_to_id, comments.telegram_album_ids, comments.telegram_audio_only, comments.telegram_reply_context, comments.telegram_sender_channel_id)
			      IS DISTINCT FROM (EXCLUDED.text, EXCLUDED.telegram_header, EXCLUDED.telegram_media_thread_id, EXCLUDED.telegram_reply_to_id, EXCLUDED.telegram_album_ids, EXCLUDED.telegram_audio_only, EXCLUDED.telegram_reply_context, EXCLUDED.telegram_sender_channel_id)
			RETURNING post_id, telegram_message_id, telegram_album_ids
		)
		DELETE FROM comments old USING stored
		WHERE old.post_id = stored.post_id AND old.telegram_message_id <> stored.telegram_message_id
		  AND old.status <> 'completed' AND NOT old.vk_publication_pending AND old.vk_media_uploads = '{}'::jsonb
		  AND COALESCE(old.vk_comment_id, 0) = 0 AND old.vk_comment_ids = '[]'::jsonb
		  AND stored.telegram_album_ids @> jsonb_build_array(old.telegram_message_id)`,
		comment.PostID, comment.TelegramMessageID, comment.Text, comment.CreatedAt, comment.Status,
		comment.TelegramMediaThreadID, comment.TelegramReplyToID, album, comment.TelegramHeader, comment.TelegramAudioOnly, comment.ReplyContext, comment.TelegramSenderChannelID)

	return err
}

// ExistingAlbumComment защищает опубликованные элементы от повторной группировки.
func (r *CommentRepository) ExistingAlbumComment(ctx context.Context, postID int64, memberIDs []int) (canonical int, split bool, err error) {
	album, err := json.Marshal(memberIDs)
	if err != nil {
		return 0, false, err
	}

	err = r.db.QueryRowContext(ctx, `
		SELECT telegram_message_id, telegram_album_ids = '[]'::jsonb
		FROM comments
		WHERE post_id = $1 AND (status = 'completed' OR vk_publication_pending
		                        OR vk_media_uploads <> '{}'::jsonb
		                        OR COALESCE(vk_comment_id, 0) > 0 OR vk_comment_ids <> '[]'::jsonb)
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
			   text, telegram_header, status, COALESCE(error_message, ''), COALESCE(retry_count, 0),
			   COALESCE(NULLIF(telegram_media_thread_id, 0), telegram_photo_thread_id), vk_attachment,
			   telegram_reply_to_id, retry_after, telegram_album_ids, vk_comment_ids, created_at, vk_publication_pending, COALESCE(vk_publication_guid::text, ''), telegram_audio_only, telegram_reply_context, telegram_sender_channel_id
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
			&comment.TelegramHeader,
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
			&comment.VKPublicationPending,
			&comment.VKPublicationGUID,
			&comment.TelegramAudioOnly,
			&comment.ReplyContext,
			&comment.TelegramSenderChannelID,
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

// SaveAudioOnly сохраняет тип исходного медиа перед публикацией ранее импортированного комментария.
func (r *CommentRepository) SaveAudioOnly(ctx context.Context, commentID int64, audioOnly bool) error {
	result, err := r.db.ExecContext(ctx, `
        UPDATE comments SET telegram_audio_only = $1 WHERE id = $2`, audioOnly, commentID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save audio classification for comment %d", commentID))
}

// CheckCommentMediaUploads проверяет позиции вложений перед скачиванием из Telegram.
func (r *CommentRepository) CheckCommentMediaUploads(ctx context.Context, commentID int64) error {
	var slot string
	err := r.db.QueryRowContext(ctx, `
		SELECT pending.key FROM comments
		CROSS JOIN LATERAL jsonb_each(comments.vk_media_uploads) AS pending(key, value)
		WHERE comments.id = $1 AND (pending.value = 'null'::jsonb OR jsonb_typeof(pending.value) = 'object') AND pending.key ~ '^[0-9]+:[0-9]+$'
		ORDER BY pending.key LIMIT 1`, commentID).Scan(&slot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}

	if err != nil {
		return err
	}

	return fmt.Errorf("comment %d media %s has an %w", commentID, slot, ErrVKUploadPending)
}

// Отсутствие позиции означает, что загрузка ещё не началась, null в JSON — что результат неизвестен, объект хранит незавершённое видео, строка — подтверждённое вложение.
func (r *CommentRepository) CommentMediaUpload(ctx context.Context, commentID int64, slot string) (string, error) {
	var exists bool
	var attachment sql.NullString

	err := r.db.QueryRowContext(ctx, `
		SELECT vk_media_uploads ? $2::text, CASE WHEN jsonb_typeof(vk_media_uploads->$2::text) = 'string'
			     THEN vk_media_uploads->>$2::text END FROM comments WHERE id = $1`,
		commentID, slot).Scan(&exists, &attachment)
	if err != nil {
		return "", err
	}

	if exists && !attachment.Valid {
		return "", fmt.Errorf("comment %d media %s has an %w", commentID, slot, ErrVKUploadPending)
	}

	return attachment.String, nil
}

func (r *CommentRepository) BeginCommentMediaUpload(ctx context.Context, commentID int64, slot string) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE comments SET vk_media_uploads = vk_media_uploads || jsonb_build_object($2::text, 'null'::jsonb)
		WHERE id = $1 AND NOT (vk_media_uploads ? $2::text)`, commentID, slot)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot begin upload for comment %d media %s: slot unavailable", commentID, slot))
}

func (r *CommentRepository) CancelCommentMediaUpload(ctx context.Context, commentID int64, slot string) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE comments SET vk_media_uploads = vk_media_uploads - $2::text
		WHERE id = $1 AND vk_media_uploads->$2::text = 'null'::jsonb`, commentID, slot)

	return err
}

func (r *CommentRepository) SaveCommentVideoReservation(ctx context.Context, commentID int64, slot, video string) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE comments SET vk_media_uploads = vk_media_uploads ||
		    jsonb_build_object($2::text, jsonb_build_object('video', $3::text))
		WHERE id = $1 AND (vk_media_uploads->$2::text = 'null'::jsonb
		   OR vk_media_uploads->$2::text = jsonb_build_object('video', $3::text))`, commentID, slot, video)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save VK video reservation for comment %d media %s", commentID, slot))
}

func (r *CommentRepository) SaveCommentRoundVideoReservation(ctx context.Context, commentID int64, slot, video string) error {
	result, err := r.db.ExecContext(ctx, `
		WITH reserved AS (
			UPDATE comments SET vk_media_uploads = vk_media_uploads ||
			    jsonb_build_object($2::text, jsonb_build_object('video', $3::text))
			WHERE id = $1 AND (vk_media_uploads->$2::text = 'null'::jsonb
			   OR vk_media_uploads->$2::text = jsonb_build_object('video', $3::text))
			RETURNING id
		)
		INSERT INTO comment_auto_wall (comment_id, video)
		SELECT id, $3 FROM reserved
		ON CONFLICT (comment_id, video) DO UPDATE SET video = EXCLUDED.video`, commentID, slot, video)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save VK round video reservation for comment %d media %s", commentID, slot))
}

func (r *CommentRepository) SaveCommentMediaUpload(ctx context.Context, commentID int64, slot, attachment string) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE comments SET vk_media_uploads = (vk_media_uploads - ('docs_save:' || $2::text)) || jsonb_build_object($2::text, $3::text)
		WHERE id = $1 AND (vk_media_uploads->$2::text = 'null'::jsonb OR vk_media_uploads->>$2::text = $3
		   OR 'video' || (vk_media_uploads->$2::text->>'video') = $3)`,
		commentID, slot, attachment)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save upload for comment %d media %s", commentID, slot))
}

// SaveCommentPhotoUpload сохраняет данные для сверки и квитанцию загрузки одним запросом.
func (r *CommentRepository) SaveCommentPhotoUpload(ctx context.Context, commentID int64, slot, attachment string, receipt domain.CommentPhotoReceipt) error {
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}

	result, err := r.db.ExecContext(ctx, `
		UPDATE comments SET vk_media_uploads = vk_media_uploads ||
		    jsonb_build_object($2::text, $3::text, 'photo:' || $3::text, $4::jsonb)
		WHERE id = $1 AND (vk_media_uploads->$2::text = 'null'::jsonb OR
		    (vk_media_uploads->>$2::text = $3 AND vk_media_uploads->('photo:' || $3::text) = $4::jsonb))`,
		commentID, slot, attachment, string(data))

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save photo upload for comment %d media %s", commentID, slot))
}

func (r *CommentRepository) CommentPhotoReceipts(ctx context.Context, commentID int64) (map[string]domain.CommentPhotoReceipt, error) {
	var data []byte
	err := r.db.QueryRowContext(ctx, `
		SELECT COALESCE((
		    SELECT jsonb_object_agg(substring(e.key FROM 7), e.value)
		    FROM jsonb_each(c.vk_media_uploads) e
		    WHERE e.key LIKE 'photo:%' AND jsonb_typeof(e.value) = 'object'
		), '{}'::jsonb)
		FROM comments c WHERE c.id = $1`, commentID).Scan(&data)
	if err != nil {
		return nil, err
	}

	var receipts map[string]domain.CommentPhotoReceipt
	if err := json.Unmarshal(data, &receipts); err != nil {
		// Ошибка JSON может содержать сохранённый ключ или содержимое квитанции.
		return nil, fmt.Errorf("invalid photo receipts for comment %d", commentID)
	}

	return receipts, nil
}

func (r *CommentRepository) SaveRepairAttachment(ctx context.Context, commentID int64, attachment string) error {
	result, err := r.db.ExecContext(ctx, "UPDATE comments SET vk_repair_attachment = $1 WHERE id = $2", attachment, commentID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save repair plan for missing comment %d", commentID))
}

func (r *CommentRepository) SaveAttachment(ctx context.Context, commentID int64, attachment string) error {
	_, err := r.db.ExecContext(ctx, `
		WITH repair AS (
			SELECT post_id, vk_comment_id FROM comments WHERE id = $2 AND vk_repair_attachment <> ''
		), updated AS (
			UPDATE comments SET vk_attachment = $1, vk_repair_attachment = '',
			        vk_video_recovery_checked = vk_video_recovery_checked OR vk_repair_attachment <> ''
			WHERE id = $2
		)
		UPDATE post_link_edits e SET payload = payload || jsonb_build_object(
			'Attachments', to_jsonb((string_to_array($1, ','))[1:2]),
			'VideoAttachments', NULL::jsonb)
		FROM repair r WHERE e.post_id = r.post_id AND e.vk_comment_id = r.vk_comment_id`, attachment, commentID)

	return err
}

// FindCommentParent распознаёт намеренно пропущенные комментарии без ID VK.
// Для родителя из нескольких частей возвращается последний ID в порядке сохранения.
// Для старой записи без массива используется vk_comment_id.
func (r *CommentRepository) FindCommentParent(ctx context.Context, postID int64, messageID int) (int64, bool, bool, error) {
	var vkID int64
	var complete bool

	err := r.db.QueryRowContext(ctx, `
		SELECT COALESCE((vk_comment_ids->>-1)::bigint, vk_comment_id, 0),
		       status = 'completed' AND NOT vk_publication_pending AND vk_repair_attachment = ''
                   AND (NOT (c.vk_media_uploads ? 'excluded_photo') OR
                        COALESCE((c.vk_comment_ids->>-1)::bigint, c.vk_comment_id, 0) > 0)
                   AND NOT EXISTS (
                       SELECT 1 FROM post_link_edits e
                       WHERE e.post_id = c.post_id AND e.vk_comment_id = c.vk_comment_id
                         AND CASE WHEN jsonb_typeof(e.payload->'VideoAttachments') = 'array'
                                  THEN jsonb_array_length(e.payload->'VideoAttachments') > 0 ELSE FALSE END
                   )
		FROM comments c
		WHERE post_id = $1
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
	var comment domain.Comment
	var vkCommentIDsJSON, albumJSON []byte

	err := r.db.QueryRowContext(ctx, `
		SELECT id, vk_comment_id, text, telegram_header, vk_attachment, vk_comment_ids, vk_repair_attachment,
		       telegram_message_id, telegram_reply_to_id, vk_publication_pending, telegram_album_ids,
		       COALESCE(vk_publication_guid::text, ''), telegram_reply_context, telegram_sender_channel_id FROM comments
		WHERE post_id = $1 AND (telegram_message_id = $2 OR telegram_album_ids @> jsonb_build_array($2::int))
		  AND status = 'completed' AND vk_comment_id > 0 AND vk_attachment LIKE $3
		ORDER BY (telegram_message_id = $2) DESC, id LIMIT 1`, postID, messageID, "%"+attachmentType+"%").
		Scan(&id, &vkCommentID, &comment.Text, &comment.TelegramHeader, &comment.VKAttachment, &vkCommentIDsJSON,
			&comment.VKRepairAttachment, &comment.TelegramMessageID, &comment.TelegramReplyToID, &comment.VKPublicationPending, &albumJSON, &comment.VKPublicationGUID, &comment.ReplyContext,
			&comment.TelegramSenderChannelID)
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

	if len(vkCommentIDs) == 0 && vkCommentID > 0 {
		vkCommentIDs = []int64{vkCommentID}
	}

	if err := json.Unmarshal(albumJSON, &comment.TelegramAlbumIDs); err != nil {
		return nil, fmt.Errorf("read album for comment %d: %w", id, err)
	}

	comment.ID = id
	comment.VKCommentID = vkCommentID
	comment.VKCommentIDs = vkCommentIDs

	return &comment, nil
}

// LockPost обеспечивает последовательную публикацию комментариев к посту, включая публикацию из команд восстановления.
func (r *CommentRepository) LockPost(ctx context.Context, postID int64) (CommentRepositoryInterface, func(), error) {
	conn, err := r.pool.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}

	unlock := func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var released bool
		if err := conn.QueryRowContext(unlockCtx, "SELECT pg_advisory_unlock($1)", -postID).Scan(&released); err != nil {
			// Соединение с неизвестным состоянием блокировки нельзя возвращать в пул.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		conn.Close()
	}
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", -postID); err != nil {
		unlock()

		return nil, nil, err
	}

	return &CommentRepository{db: conn, pool: r.pool}, unlock, nil
}

// BeginCommentPublication фиксирует попытку перед запросом в VK.
func (r *CommentRepository) BeginCommentPublication(ctx context.Context, commentID int64) error {
	result, err := r.db.ExecContext(ctx, `
		UPDATE comments SET vk_publication_pending = TRUE
		WHERE id = $1 AND NOT vk_publication_pending`, commentID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("comment %d has an unresolved VK publication or is missing", commentID))
}

func (r *CommentRepository) CancelCommentPublication(ctx context.Context, commentID int64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE comments SET vk_publication_pending = FALSE WHERE id = $1", commentID)

	return err
}

func requirePublicationUpdate(result sql.Result, err error, message string) error {
	if err != nil {
		return err
	}

	count, err := result.RowsAffected()
	if err == nil && count != 1 {
		return fmt.Errorf("%s", message)
	}

	return err
}

func (r *CommentRepository) SaveVKCommentIDs(ctx context.Context, commentID int64, vkCommentIDs []int64) error {
	ids, err := json.Marshal(vkCommentIDs)
	if err != nil {
		return err
	}

	result, err := r.db.ExecContext(ctx, `
		UPDATE comments SET vk_comment_ids = $1, vk_publication_pending = FALSE WHERE id = $2`,
		string(ids), commentID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save VK IDs for missing comment %d", commentID))
}

func (r *CommentRepository) MarkCompleted(ctx context.Context, commentID, vkCommentID int64, edit *domain.PostLinkEdit, vkCommentIDs []int64) error {
	data, err := linkEditJSON(edit)
	if err != nil {
		return err
	}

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

func (r *CommentRepository) MarkUploadTooLarge(ctx context.Context, commentID int64, reason string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE comments SET status = $2, error_message = $3 WHERE id = $1`,
		commentID, domain.StatusUploadTooLarge, reason)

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

// SaveRoundVideoRepair также обновляет очередь правок ссылок, чтобы межпостовая правка не вернула временную ссылку на видео.
func (r *CommentRepository) SaveRoundVideoRepair(ctx context.Context, comment *domain.Comment, attachment, text, oldLink string) error {
	_, err := r.db.ExecContext(ctx, `
		WITH repaired AS (
			UPDATE comments SET vk_attachment = $2, vk_video_recovery_checked = TRUE, vk_repair_attachment = '' WHERE id = $1
			RETURNING post_id, vk_comment_id
		)
		UPDATE post_link_edits e SET payload = payload || jsonb_build_object(
			'Attachments', to_jsonb((string_to_array($2, ','))[1:2]),
			'VideoAttachments', NULL::jsonb,
			'SentText', $3::text,
			'OriginalText', CASE
				WHEN $4 <> '' AND right(payload->>'OriginalText', char_length($4)) = $4
				THEN rtrim(left(payload->>'OriginalText', -char_length($4)), chr(10))
				ELSE payload->>'OriginalText'
			END)
		FROM repaired r WHERE e.post_id = r.post_id AND e.vk_comment_id = r.vk_comment_id`,
		comment.ID, attachment, text, oldLink)

	return err
}
