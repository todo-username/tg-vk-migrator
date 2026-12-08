package vk

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/object"
)

func (c *Client) RecentAutoWallPosts(ctx context.Context, groupID int64) ([]object.WallWallpost, error) {
	res, err := c.api.WallGet(api.Params{"owner_id": -groupID, "count": 100, "filter": "owner"}.WithContext(ctx))
	return res.Items, err
}

func (c *Client) ReadAutoWallPost(ctx context.Context, groupID, postID int64) (*object.WallWallpost, error) {
	res, err := c.api.WallGetByID(api.Params{"posts": fmt.Sprintf("-%d_%d", groupID, postID)}.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	if len(res.Items) == 0 {
		return nil, nil
	}
	if len(res.Items) != 1 || int64(res.Items[0].ID) != postID || int64(res.Items[0].OwnerID) != -groupID {
		return nil, errors.New("unexpected VK wall response")
	}
	if bool(res.Items[0].IsDeleted) {
		return nil, nil
	}
	return &res.Items[0], nil
}

func (c *Client) VerifyAutoWallVideo(ctx context.Context, groupID, videoID int64, ref string) error {
	res, err := c.api.VideoGet(api.Params{"videos": ref}.WithContext(ctx))
	if err != nil {
		return err
	}
	if len(res.Items) == 1 {
		video := res.Items[0]
		if int64(video.OwnerID) == -groupID && int64(video.ID) == videoID && video.Type == "short_video" &&
			video.Processing == 0 && (strings.TrimSpace(video.Player) != "" || video.Files != (object.VideoVideoFiles{})) {
			return nil
		}
	}
	return errors.New("VK did not confirm availability of the exact clip")
}

func (c *Client) SnapshotAutoWallComment(ctx context.Context, groupID, parentID, videoID int64, ids []int64) (string, error) {
	matches := 0
	type part struct {
		ID, Reply int
		Parents   []int
		Text      string
		Media     []string
	}
	var parts []part
	for _, id := range ids {
		item, err := c.readComment(ctx, groupID, parentID, id)
		if err != nil {
			return "", err
		}
		snapshot := part{ID: item.ID, Reply: item.ReplyToComment, Parents: item.ParentsStack, Text: item.Text}
		for _, attachment := range nativeCommentAttachments(item) {
			ref := visibleCommentAttachment(attachment)
			if ref == "" {
				return "", errors.New("unrecognized native VK attachment")
			}
			snapshot.Media = append(snapshot.Media, ref)
			if ref == fmt.Sprintf("video%d_%d", -groupID, videoID) {
				matches++
			}
		}
		parts = append(parts, snapshot)
	}
	if matches != 1 {
		return "", errors.New("VK comment does not uniquely contain the native clip")
	}
	data, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

type noWallDeleteRedirect struct{}

func (c *Client) DeleteAutoWallPostOnce(ctx context.Context, groupID, postID int64) error {
	ctx = context.WithValue(ctx, noWallDeleteRedirect{}, true)
	result, err := c.api.WallDelete(api.Params{"owner_id": -groupID, "post_id": postID}.WithContext(ctx))
	if err != nil {
		return err
	}
	if result != 1 {
		return errors.New("VK did not acknowledge wall deletion")
	}
	return nil
}
