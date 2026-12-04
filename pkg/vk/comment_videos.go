package vk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/object"
)

// ErrCommentVideosProcessing means VK has yet to confirm every video is ready.
var ErrCommentVideosProcessing = errors.New("VK comment videos are not ready")

const commentVideoWait = 90 * time.Second

// PrepareCommentVideos waits up to commentVideoWait for uploaded videos.
func (c *Client) PrepareCommentVideos(ctx context.Context, attachments []string) ([]string, error) {
	return c.prepareCommentVideos(ctx, attachments, commentVideoWait)
}

func (c *Client) prepareCommentVideos(ctx context.Context, attachments []string, timeout time.Duration) ([]string, error) {
	return c.resolveCommentVideos(ctx, attachments, nil, timeout)
}

// CheckCommentVideos checks just the pending uploads once, retaining attachments
// VK has already displayed. A processing result retains the entire ordered
// attachment list so callers can persist access keys for the next check.
func (c *Client) CheckCommentVideos(ctx context.Context, attachments, published []string) ([]string, error) {
	return c.resolveCommentVideos(ctx, attachments, published, 0)
}

func (c *Client) resolveCommentVideos(ctx context.Context, attachments, published []string, timeout time.Duration) ([]string, error) {
	pending := make(map[string]string)
	resolved := make(map[string]string)
	for i, attachment := range attachments {
		if id, ok := strings.CutPrefix(attachment, "video"); ok && !slices.Contains(published, attachment) {
			owner, rest, ownerOK := strings.Cut(id, "_")
			number, key, keyed := strings.Cut(rest, "_")
			ownerID, ownerErr := strconv.ParseInt(owner, 10, 64)
			videoID, videoErr := strconv.ParseInt(number, 10, 64)
			if !ownerOK || ownerErr != nil || videoErr != nil || ownerID == 0 || videoID <= 0 ||
				strings.HasPrefix(owner, "+") || strings.HasPrefix(number, "+") || keyed && (key == "" || strings.ContainsAny(key, " ,\t\r\n")) {
				return nil, fmt.Errorf("invalid VK comment video attachment at position %d", i+1)
			}
			if !keyed {
				// A previous check may have added a key to a legacy attachment.
				for _, sent := range published {
					if strings.HasPrefix(sent, attachment+"_") {
						resolved[attachment] = sent
						break
					}
				}
			}
			if resolved[attachment] == "" {
				pending[id] = fmt.Sprintf("%d_%d", ownerID, videoID)
			}
		}
	}
	if len(pending) == 0 && len(resolved) == 0 {
		return attachments, nil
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
	observed := make(map[string]object.VideoVideo)
	var checkErr error
	for len(pending) > 0 && waitCtx.Err() == nil {
		ids := make([]string, 0, len(pending))
		for id := range pending {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		response, err := c.api.VideoGet(api.Params{"videos": strings.Join(ids, ",")}.WithContext(waitCtx))
		if err != nil && waitCtx.Err() == nil {
			checkErr = err
			break
		}
		for _, video := range response.Items {
			identity := fmt.Sprintf("%d_%d", video.OwnerID, video.ID)
			observed[identity] = video
			// Player is optional metadata. Match the requested identity and
			// wait only while VK reports processing or omits the item.
			for requested, id := range pending {
				if identity != id {
					continue
				}
				if requested == id && video.AccessKey != "" {
					resolved["video"+requested] = "video" + requested + "_" + video.AccessKey
				}
				if video.Processing == 0 {
					delete(pending, requested)
				}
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
		return nil, err
	}

	updated := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		id, video := strings.CutPrefix(attachment, "video")
		if identity, waiting := pending[id]; video && waiting {
			ownerID, videoID, _ := strings.Cut(identity, "_")
			item, found := observed[identity]
			var processing any
			if found {
				processing = item.Processing
			}
			c.log.Warn("VK comment video is not ready",
				"owner_id", ownerID, "video_id", videoID, "returned", found,
				"processing", processing, "type", item.Type, "has_player", strings.TrimSpace(item.Player) != "",
				"has_access_key", item.AccessKey != "", "request_has_access_key", id != identity)
		}
		if updated := resolved[attachment]; updated != "" {
			attachment = updated
		}
		updated = append(updated, attachment)
	}
	if checkErr != nil {
		return updated, fmt.Errorf("check VK comment video: %w", checkErr)
	}
	if len(pending) > 0 {
		return updated, ErrCommentVideosProcessing
	}
	return updated, nil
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
