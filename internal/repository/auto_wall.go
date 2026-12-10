package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
)

type AutoWallVideo struct {
	CommentID, MediaID, PostID, ParentID, WallID int64
	Manual                                       bool
	Video, State, Snapshot                       string
	ReservedAt                                   time.Time
	Completed                                    bool
	VKCommentIDs                                 []int64
}

func (r *PostRepository) AutoWallVideos(ctx context.Context, mapping domain.ChannelMapping, cleanup bool) ([]AutoWallVideo, error) {
	rows, err := r.db.QueryContext(ctx, `
		WITH candidates AS (
			SELECT a.comment_id, 0::bigint AS media_id, p.id, COALESCE(p.vk_post_id, 0) AS parent,
			       a.wall_id, a.video, a.state, a.snapshot, a.reserved_at, c.status = 'completed' AS completed,
			       c.vk_comment_ids, FALSE AS manual
			FROM comment_auto_wall a JOIN comments c ON c.id = a.comment_id JOIN posts p ON p.id = c.post_id
			WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2
			UNION ALL
			SELECT 0, m.id, p.id, COALESCE(p.vk_post_id, 0), a.wall_id, a.video, a.state, a.snapshot, a.reserved_at,
			       p.status = 'completed' AND m.status = 'completed' AND m.vk_attachment_type = 'video'
			       AND m.vk_attachment_id = a.video, '[]'::jsonb, a.manual
			FROM media_auto_wall a JOIN media m ON m.id = a.media_id JOIN posts p ON p.id = m.post_id
			WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2
		)
		SELECT * FROM candidates WHERE
			state = 'watching' AND (manual OR reserved_at > now() - interval '24 hours')
			OR $3 AND (state = 'deleting' OR state = 'seen' AND completed)
		ORDER BY (state = 'deleting') DESC, reserved_at, comment_id, media_id, video LIMIT 100`,
		mapping.TelegramChannelID, mapping.VKGroupID, cleanup)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	var videos []AutoWallVideo
	for rows.Next() {
		var v AutoWallVideo
		var ids []byte
		if err := rows.Scan(&v.CommentID, &v.MediaID, &v.PostID, &v.ParentID, &v.WallID, &v.Video, &v.State, &v.Snapshot, &v.ReservedAt, &v.Completed, &ids, &v.Manual); err != nil {
			return nil, err
		}

		if err := json.Unmarshal(ids, &v.VKCommentIDs); err != nil {
			return nil, err
		}
		videos = append(videos, v)
	}

	return videos, rows.Err()
}

func (r *PostRepository) SetAutoWallState(ctx context.Context, v AutoWallVideo, wallID int64, state, snapshot string) error {
	if v.MediaID != 0 {
		result, err := r.db.ExecContext(ctx, `
			UPDATE media_auto_wall SET wall_id = $3, state = $4, snapshot = $7
			WHERE media_id = $1 AND video = $2 AND state = $5 AND wall_id = $6
			  AND ($4 <> 'deleting' OR EXISTS (
			    SELECT 1 FROM media m JOIN posts p ON p.id = m.post_id
			    WHERE m.id = $1 AND m.status = 'completed' AND m.vk_attachment_type = 'video'
			      AND m.vk_attachment_id = $2 AND p.status = 'completed' AND p.vk_post_id = $8
			      AND NOT EXISTS (SELECT 1 FROM posts mapped WHERE mapped.vk_group_id = p.vk_group_id AND mapped.vk_post_id = $3)
			  ))`, v.MediaID, v.Video, wallID, state, v.State, v.WallID, snapshot, v.ParentID)

		return requirePublicationUpdate(result, err, fmt.Sprintf("VK auto wall state changed for media %d", v.MediaID))
	}

	ids, err := json.Marshal(v.VKCommentIDs)
	if err != nil {
		return err
	}

	result, err := r.db.ExecContext(ctx, `
		UPDATE comment_auto_wall SET wall_id = $3, state = $4, snapshot = $7
		WHERE comment_id = $1 AND video = $2 AND state = $5 AND wall_id = $6
		  AND ($4 <> 'deleting' OR EXISTS (
		    SELECT 1 FROM comments c JOIN posts p ON p.id = c.post_id
		    WHERE c.id = $1 AND c.status = 'completed' AND c.vk_comment_ids = $8::jsonb
		      AND p.vk_post_id = $9 AND NOT EXISTS (
		        SELECT 1 FROM posts mapped WHERE mapped.vk_group_id = p.vk_group_id AND mapped.vk_post_id = $3
		      )
		  ))`, v.CommentID, v.Video, wallID, state, v.State, v.WallID, snapshot, ids, v.ParentID)

	return requirePublicationUpdate(result, err, fmt.Sprintf("VK auto wall state changed for comment %d", v.CommentID))
}

func (r *PostRepository) HasWallMapping(ctx context.Context, groupID, wallID int64) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM posts WHERE vk_group_id = $1 AND vk_post_id = $2)`, groupID, wallID).Scan(&exists)

	return exists, err
}

// RegisterAutoWallPair ставит на сверку одну явно указанную пару из сохранённой миграции.
func (r *PostRepository) RegisterAutoWallPair(ctx context.Context, mapping domain.ChannelMapping, mediaID, messageID, parentID, wallID int64) error {
	_, err := r.db.ExecContext(ctx, `
		INSERT INTO media_auto_wall (media_id, video, reserved_at, wall_id, manual)
		SELECT m.id, m.vk_attachment_id, m.uploaded_at, $6, TRUE
		FROM media m JOIN posts p ON p.id = m.post_id
		WHERE m.id = $3 AND p.telegram_message_id = $4 AND p.vk_post_id = $5
		  AND p.telegram_channel_id = $1 AND p.vk_group_id = $2 AND p.status = 'completed'
		  AND m.status = 'completed' AND m.vk_attachment_type = 'video' AND m.uploaded_at IS NOT NULL
		ON CONFLICT (media_id, video) DO NOTHING`, mapping.TelegramChannelID, mapping.VKGroupID, mediaID, messageID, parentID, wallID)

	return err
}
