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
