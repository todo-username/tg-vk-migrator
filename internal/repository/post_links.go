package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/telegram-vk-migrator/internal/domain"
)

type PendingPostLinkEdit struct {
	domain.ChannelMapping
	domain.PostLinkEdit
	CommentID   int64
	PostID      int64
	VKPostID    int64
	VKCommentID int64
}

func linkEditJSON(edit *domain.PostLinkEdit) ([]byte, error) {
	if edit == nil {
		return nil, nil
	}

	return json.Marshal(edit)
}

func (r *PostRepository) PendingLinkEdits(ctx context.Context, mapping domain.ChannelMapping) ([]PendingPostLinkEdit, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT e.post_id, p.vk_post_id, e.vk_comment_id, e.payload
		FROM post_link_edits e JOIN posts p ON p.id = e.post_id
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2
		  AND e.next_attempt_at <= NOW()
		ORDER BY e.next_attempt_at, e.post_id, e.vk_comment_id
		LIMIT 50`, mapping.TelegramChannelID, mapping.VKGroupID)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	var edits []PendingPostLinkEdit
	for rows.Next() {
		edit := PendingPostLinkEdit{ChannelMapping: mapping}
		var data []byte
		if err := rows.Scan(&edit.PostID, &edit.VKPostID, &edit.VKCommentID, &data); err != nil {
			return nil, err
		}

		if err := json.Unmarshal(data, &edit.PostLinkEdit); err != nil {
			return nil, err
		}

		edits = append(edits, edit)
	}

	return edits, rows.Err()
}

// ReloadCommentLinkEdit перечитывает правку после получения блокировки комментариев к посту.
func (r *PostRepository) ReloadCommentLinkEdit(ctx context.Context, edit PendingPostLinkEdit) (*PendingPostLinkEdit, error) {
	var data []byte
	err := r.db.QueryRowContext(ctx, `
		SELECT e.payload, COALESCE((
		    SELECT c.id FROM comments c WHERE c.post_id = e.post_id AND c.vk_comment_id = e.vk_comment_id
		), 0)
		FROM post_link_edits e
		WHERE e.post_id = $1 AND e.vk_comment_id = $2 AND e.next_attempt_at <= NOW()
		  AND NOT EXISTS (
		      SELECT 1 FROM comments c WHERE c.post_id = e.post_id AND c.vk_comment_id = e.vk_comment_id
		        AND (c.vk_repair_attachment <> '' OR c.vk_publication_pending)
		  )`, edit.PostID, edit.VKCommentID).Scan(&data, &edit.CommentID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}
	edit.PostLinkEdit = domain.PostLinkEdit{}

	if err := json.Unmarshal(data, &edit.PostLinkEdit); err != nil {
		return nil, err
	}

	return &edit, nil
}

func (r *PostRepository) RecordLinkEdit(ctx context.Context, edit PendingPostLinkEdit, unresolved bool) error {
	if !unresolved {
		_, err := r.db.ExecContext(ctx, "DELETE FROM post_link_edits WHERE post_id = $1 AND vk_comment_id = $2",
			edit.PostID, edit.VKCommentID)

		return err
	}

	data, err := linkEditJSON(&edit.PostLinkEdit)
	if err != nil {
		return err
	}

	_, err = r.db.ExecContext(ctx, `
		UPDATE post_link_edits SET payload = $3, next_attempt_at = NOW() + INTERVAL '5 minutes'
		WHERE post_id = $1 AND vk_comment_id = $2`, edit.PostID, edit.VKCommentID, data)

	return err
}
