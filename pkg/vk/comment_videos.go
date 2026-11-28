package vk

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
)

// PrepareCommentVideos keeps clips as native attachments. Ordinary videos
// without a player by the deadline are shared by link.
func (c *Client) PrepareCommentVideos(ctx context.Context, attachments []string) ([]string, string, error) {
	return c.prepareCommentVideos(ctx, attachments, 90*time.Second)
}

func (c *Client) prepareCommentVideos(ctx context.Context, attachments []string, timeout time.Duration) ([]string, string, error) {
	return c.resolveCommentVideos(ctx, attachments, nil, timeout)
}

// CheckCommentVideos checks just the pending uploads once, retaining attachments
// VK has already displayed.
func (c *Client) CheckCommentVideos(ctx context.Context, attachments, published []string) ([]string, string, error) {
	return c.resolveCommentVideos(ctx, attachments, published, 0)
}

func (c *Client) resolveCommentVideos(ctx context.Context, attachments, published []string, timeout time.Duration) ([]string, string, error) {
	pending := make(map[string]struct{})
	for _, attachment := range attachments {
		if id, ok := strings.CutPrefix(attachment, "video"); ok && !slices.Contains(published, attachment) {
			pending[id] = struct{}{}
		}
	}
	if len(pending) == 0 {
		return attachments, "", nil
	}

	waitCtx := ctx
	var tick <-chan time.Time
	if timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		tick = ticker.C
	}
	for len(pending) > 0 && waitCtx.Err() == nil {
		ids := make([]string, 0, len(pending))
		for id := range pending {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		response, err := c.api.VideoGet(api.Params{"videos": strings.Join(ids, ",")}.WithContext(waitCtx))
		if err != nil && waitCtx.Err() == nil {
			return nil, "", fmt.Errorf("check VK comment video: %w", err)
		}
		for _, video := range response.Items {
			id := fmt.Sprintf("%d_%d", video.OwnerID, video.ID)
			if _, ok := pending[id]; !ok || video.Processing != 0 {
				continue
			}
			if video.Type == "short_video" || strings.TrimSpace(video.Player) != "" {
				delete(pending, id)
			}
		}
		if tick == nil {
			break
		}
		if len(pending) > 0 {
			select {
			case <-waitCtx.Done():
			case <-tick:
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}

	var links []string
	ready := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		id, video := strings.CutPrefix(attachment, "video")
		if _, waiting := pending[id]; video && waiting {
			links = append(links, "https://vk.ru/video"+id)
			continue
		}
		ready = append(ready, attachment)
	}
	return ready, strings.Join(links, "\n"), nil
}

// CommentWithOnlyVideoLink recognizes a comment published with our video
// fallback. A comment containing an attachment or a different link is ignored.
func (c *Client) CommentWithOnlyVideoLink(ctx context.Context, groupID, commentID int64, videoID string) (string, string, error) {
	response, err := c.api.WallGetComment(api.Params{
		"owner_id": -groupID, "comment_id": commentID,
	}.WithContext(ctx))
	if err != nil {
		return "", "", fmt.Errorf("read VK comment %d: %w", commentID, err)
	}
	for _, comment := range response.Items {
		if int64(comment.ID) != commentID || len(comment.Attachments) != 0 {
			continue
		}
		text := strings.TrimSpace(comment.Text)
		for _, kind := range []string{"clip", "video"} {
			link := "https://vk.ru/" + kind + videoID
			if text == link {
				return "", link, nil
			}
			if prefix, ok := strings.CutSuffix(text, "\n"+link); ok {
				return strings.TrimSpace(prefix), link, nil
			}
		}
	}
	return "", "", nil
}
