package repository

import (
	"context"
	"encoding/json"
	"fmt"
)

type CommentPhotoExclusion struct {
	Slot     string `json:"slot"`
	PhotoID  int64  `json:"photo_id"`
	Reason   string `json:"reason"`
	Position int    `json:"position"`
	Restored bool   `json:"restored"`
	VKState  string `json:"vk_state,omitempty"`
	Parts    []int  `json:"parts,omitempty"`
}

func (r *CommentRepository) CommentPhotoExclusion(ctx context.Context, id int64) (CommentPhotoExclusion, error) {
	var exclusion CommentPhotoExclusion
	var data []byte
	err := r.db.QueryRowContext(ctx, `SELECT COALESCE(vk_media_uploads->'excluded_photo', '{}') FROM comments WHERE id = $1`, id).Scan(&data)
	if err != nil {
		return exclusion, err
	}

	err = json.Unmarshal(data, &exclusion)

	return exclusion, err
}

// ExcludeCommentPhoto вызывается под блокировкой комментариев поста.
func (r *CommentRepository) ExcludeCommentPhoto(ctx context.Context, id, postID int64, exclusion CommentPhotoExclusion) error {
	data, err := json.Marshal(exclusion)
	if err != nil {
		return err
	}

	result, err := r.db.ExecContext(ctx, `UPDATE comments SET vk_media_uploads =
		jsonb_set(vk_media_uploads, '{excluded_photo}', $4::jsonb)
		WHERE id = $1 AND post_id = $2 AND status IN ('pending', 'failed')
		  AND NOT vk_publication_pending AND COALESCE(vk_comment_id, 0) = 0 AND vk_comment_ids = '[]'
		  AND COALESCE(vk_attachment, '') = '' AND vk_repair_attachment = ''
		  AND NOT (vk_media_uploads ? $3)
		  AND (NOT (vk_media_uploads ? 'excluded_photo') OR vk_media_uploads->'excluded_photo' = $4::jsonb)
		  AND NOT EXISTS (SELECT 1 FROM jsonb_each(vk_media_uploads) e
		      WHERE e.key ~ '^[0-9]+:[0-9]+$' AND jsonb_typeof(e.value) <> 'string')`,
		id, postID, exclusion.Slot, string(data))

	return requirePublicationUpdate(result, err, fmt.Sprintf("comment %d not eligible for photo exclusion", id))
}

func (r *CommentRepository) SaveExcludedPhotoParts(ctx context.Context, id int64, position int, parts []int) error {
	data, err := json.Marshal(parts)
	if err != nil {
		return err
	}

	result, err := r.db.ExecContext(ctx, `UPDATE comments SET vk_media_uploads =
		jsonb_set(jsonb_set(vk_media_uploads, '{excluded_photo,position}', to_jsonb($2::int)),
		           '{excluded_photo,parts}', $3::jsonb)
		WHERE id = $1 AND vk_media_uploads->'excluded_photo'->>'position' IN ('-1', $2::int::text)
		  AND COALESCE(vk_media_uploads->'excluded_photo'->'parts', $3::jsonb) = $3::jsonb`, id, position, string(data))

	return requirePublicationUpdate(result, err, "excluded photo position or part layout changed")
}

// SaveCommentPhotoRestoreState закрепляет текст и reply до попытки редактирования VK.
func (r *CommentRepository) SaveCommentPhotoRestoreState(ctx context.Context, id int64, state string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE comments SET vk_media_uploads =
		jsonb_set(vk_media_uploads, '{excluded_photo,vk_state}', to_jsonb($2::text))
		WHERE id = $1 AND status = 'completed' AND NOT vk_publication_pending
		  AND vk_media_uploads->'excluded_photo'->>'restored' = 'false'
		  AND COALESCE(vk_media_uploads->'excluded_photo'->>'vk_state', $2) = $2`, id, state)

	return requirePublicationUpdate(result, err, "comment photo restoration state changed")
}

// FinishCommentPhotoRestore сохраняет новый состав либо возвращает в очередь комментарий без VK ID.
func (r *CommentRepository) FinishCommentPhotoRestore(ctx context.Context, id int64, previous, desired string, requeue bool) error {
	result, err := r.db.ExecContext(ctx, `UPDATE comments SET
		vk_media_uploads = jsonb_set(vk_media_uploads, '{excluded_photo,restored}', 'true'),
		vk_attachment = $3, status = CASE WHEN $4 THEN 'pending' ELSE status END
		WHERE id = $1 AND status = 'completed' AND NOT vk_publication_pending
		  AND COALESCE(vk_attachment, '') = $2 AND vk_media_uploads->'excluded_photo'->>'restored' = 'false'`,
		id, previous, desired, requeue)

	return requirePublicationUpdate(result, err, "comment photo exclusion changed")
}
