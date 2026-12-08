package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
)

type AutoWallVideo struct {
	CommentID, PostID, ParentID, WallID int64
	Video, State, Snapshot              string
	ReservedAt                          time.Time
	Completed                           bool
	VKCommentIDs                        []int64
}

func (r *PostRepository) AutoWallVideos(ctx context.Context, mapping domain.ChannelMapping, cleanup bool) ([]AutoWallVideo, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT a.comment_id, p.id, COALESCE(p.vk_post_id, 0), a.wall_id, a.video,
		       a.state, a.snapshot, a.reserved_at, c.status = 'completed', c.vk_comment_ids
		FROM comment_auto_wall a JOIN comments c ON c.id = a.comment_id JOIN posts p ON p.id = c.post_id
		WHERE p.telegram_channel_id = $1 AND p.vk_group_id = $2 AND (
			a.state = 'watching' AND a.reserved_at > now() - interval '24 hours'
			OR $3 AND (a.state = 'deleting' OR a.state = 'seen' AND c.status = 'completed'))
		ORDER BY (a.state = 'deleting') DESC, a.reserved_at, a.comment_id, a.video LIMIT 100`,
		mapping.TelegramChannelID, mapping.VKGroupID, cleanup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var videos []AutoWallVideo
	for rows.Next() {
		var v AutoWallVideo
		var ids []byte
		if err := rows.Scan(&v.CommentID, &v.PostID, &v.ParentID, &v.WallID, &v.Video, &v.State, &v.Snapshot, &v.ReservedAt, &v.Completed, &ids); err != nil {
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
