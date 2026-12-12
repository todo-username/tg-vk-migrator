package repository

import (
	"context"
	"database/sql"
)

func (r *CommentRepository) StoreDocumentSave(ctx context.Context, id int64, slot, sealed string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE comments SET vk_media_uploads =
		vk_media_uploads || jsonb_build_object('docs_save:' || $2::text, $3::text)
		WHERE id = $1 AND vk_media_uploads->$2::text = 'null'::jsonb AND NOT vk_publication_pending`, id, slot, sealed)

	return requirePublicationUpdate(result, err, "comment document reservation changed")
}

func (r *CommentRepository) ReadDocumentSave(ctx context.Context, id int64, slot string) (string, error) {
	var sealed string
	err := r.db.QueryRowContext(ctx, `SELECT COALESCE(vk_media_uploads->>('docs_save:' || $2::text), '')
		FROM comments WHERE id = $1 AND vk_media_uploads->$2::text = 'null'::jsonb AND NOT vk_publication_pending`, id, slot).Scan(&sealed)
	if err == sql.ErrNoRows {
		return "", ErrVKUploadPending
	}

	return sealed, err
}

// RearmLegacyCommentDocument разрешает ровно одну ручную попытку для старой резервации.
func (r *CommentRepository) RearmLegacyCommentDocument(ctx context.Context, id int64, slot string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE comments SET vk_media_uploads =
		(vk_media_uploads - $2::text) || jsonb_build_object('docs_rearmed:' || $2::text, true)
		WHERE id = $1 AND vk_media_uploads->$2::text = 'null'::jsonb
		  AND NOT (vk_media_uploads ? ('docs_save:' || $2::text))
		  AND NOT (vk_media_uploads ? ('docs_rearmed:' || $2::text))
		  AND NOT vk_publication_pending AND COALESCE(vk_comment_id, 0) = 0 AND vk_comment_ids = '[]'
		  AND COALESCE(vk_attachment, '') = '' AND vk_repair_attachment = ''
		  AND status IN ('failed', 'pending')`, id, slot)

	return requirePublicationUpdate(result, err, "legacy document reservation is not eligible or was already rearmed")
}

// HasPendingDocumentSave проверяет наличие защищённой операции с открытой резервацией у пары.
func (r *PostRepository) HasPendingDocumentSave(ctx context.Context, channelID, groupID int64) (bool, error) {
	var pending bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM posts p JOIN comments c ON c.post_id = p.id
		CROSS JOIN LATERAL jsonb_object_keys(c.vk_media_uploads) AS entry(key)
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2
		  AND starts_with(entry.key, 'docs_save:')
		  AND c.vk_media_uploads -> substring(entry.key FROM 11) = 'null'::jsonb
	)`, channelID, groupID).Scan(&pending)

	return pending, err
}

// ReadDocumentSaveForExport сверяет принадлежность открытого слота одним запросом.
func (r *CommentRepository) ReadDocumentSaveForExport(ctx context.Context, channel, group, post, vkPost, comment int64,
	tgPost, tgMedia int, slot string) (string, error) {
	var sealed string
	err := r.db.QueryRowContext(ctx, `SELECT c.vk_media_uploads ->> ('docs_save:' || $8::text)
		FROM comments c JOIN posts p ON p.id = c.post_id
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2 AND p.id = $3
		  AND p.vk_post_id = $4 AND c.id = $5 AND p.telegram_message_id = $6
		  AND (c.telegram_message_id = $7 OR c.telegram_album_ids @> jsonb_build_array($7::integer))
		  AND c.vk_media_uploads -> $8::text = 'null'::jsonb
		  AND c.vk_media_uploads ? ('docs_save:' || $8::text)
		  AND NOT c.vk_publication_pending AND c.status <> 'completed'`,
		channel, group, post, vkPost, comment, tgPost, tgMedia, slot).Scan(&sealed)
	if err == sql.ErrNoRows {
		return "", ErrVKUploadPending
	}

	return sealed, err
}

// AdoptCommentDocument завершает открытый слот и сохраняет зашифрованный журнал.
func (r *CommentRepository) AdoptCommentDocument(ctx context.Context, id int64, slot, sealed, document, attachment string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE comments SET vk_media_uploads =
		vk_media_uploads || jsonb_build_object($2::text, $5::text, 'docs_adopted:' || $2::text, $4::text)
		WHERE id = $1 AND vk_media_uploads->$2::text = 'null'::jsonb
		  AND vk_media_uploads->>('docs_save:' || $2::text) = $3
		  AND NOT (vk_media_uploads ? ('docs_adopted:' || $2::text))
		  AND NOT vk_publication_pending AND COALESCE(vk_comment_id, 0) = 0 AND vk_comment_ids = '[]'
		  AND COALESCE(vk_attachment, '') = '' AND vk_repair_attachment = ''
		  AND status IN ('failed', 'pending')`, id, slot, sealed, document, attachment)

	return requirePublicationUpdate(result, err, "comment document reservation or publication changed")
}

// CheckCommentDocumentAdoption допускает повтор только для того же документа и цели.
func (r *CommentRepository) CheckCommentDocumentAdoption(ctx context.Context, channel, group, post, vkPost, comment int64,
	tgPost, tgMedia int, slot, document string) error {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM comments c JOIN posts p ON p.id = c.post_id
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2 AND p.id = $3
		  AND p.vk_post_id = $4 AND c.id = $5 AND p.telegram_message_id = $6
		  AND (c.telegram_message_id = $7 OR c.telegram_album_ids @> jsonb_build_array($7::integer))
		  AND c.vk_media_uploads->>('docs_adopted:' || $8::text) = $9
		  AND (c.vk_media_uploads->>$8::text = 'doc' || $9::text OR
		       starts_with(c.vk_media_uploads->>$8::text, 'doc' || $9::text || '_'))
	)`, channel, group, post, vkPost, comment, tgPost, tgMedia, slot, document).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return ErrVKUploadPending
	}

	return nil
}
