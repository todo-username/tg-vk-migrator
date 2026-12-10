package repository

import (
	"context"
	"fmt"
)

func (r *PostRepository) BeginPoll(ctx context.Context, postID int64) (string, error) {
	var attachment string
	if err := r.db.QueryRowContext(ctx, `
  SELECT vk_poll_attachment FROM posts WHERE id=$1`, postID).Scan(&attachment); err != nil || attachment != "" {
		return attachment, err
	}

	result, err := r.db.ExecContext(ctx, `
  UPDATE posts SET vk_poll_pending=TRUE
  WHERE id=$1 AND status='processing' AND vk_poll_attachment='' AND NOT vk_poll_pending`, postID)

	return "", requirePublicationUpdate(result, err, fmt.Sprintf("post %d has an unresolved VK poll or is no longer available for poll creation", postID))
}

func (r *PostRepository) SavePoll(ctx context.Context, postID int64, attachment string) error {
	result, err := r.db.ExecContext(ctx, `
  UPDATE posts SET vk_poll_attachment=$2,vk_poll_pending=FALSE
  WHERE id=$1 AND (vk_poll_pending OR vk_poll_attachment=$2)`, postID, attachment)

	return requirePublicationUpdate(result, err, fmt.Sprintf("cannot save VK poll for post %d", postID))
}

func (r *PostRepository) CancelPoll(ctx context.Context, postID int64) error {
	_, err := r.db.ExecContext(ctx, "UPDATE posts SET vk_poll_pending=FALSE WHERE id=$1", postID)

	return err
}
