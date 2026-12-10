package vk

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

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
	return c.verifyAutoWallVideo(ctx, groupID, videoID, ref, true)
}

func (c *Client) VerifyAutoWallPostVideo(ctx context.Context, groupID, videoID int64, ref string) error {
	return c.verifyAutoWallVideo(ctx, groupID, videoID, ref, false)
}

func (c *Client) verifyAutoWallVideo(ctx context.Context, groupID, videoID int64, ref string, clipOnly bool) error {
	var res struct {
		Items []struct {
			OwnerID                  int64               `json:"owner_id"`
			ID                       int64               `json:"id"`
			Type                     string              `json:"type"`
			Processing               int                 `json:"processing"`
			ContentRestricted        int                 `json:"content_restricted"`
			ContentRestrictedMessage string              `json:"content_restricted_message"`
			CanPlay                  *object.BaseBoolInt `json:"can_play"`
			Restriction              *struct {
				CanPlay *object.BaseBoolInt `json:"can_play"`
			} `json:"restriction"`
		} `json:"items"`
	}

	err := c.api.RequestUnmarshal("video.get", &res, api.Params{
		"videos":   ref,
		"extended": false,
	}.WithContext(ctx))
	if err != nil {
		return err
	}

	if len(res.Items) == 1 {
		video := res.Items[0]

		if video.OwnerID == -groupID &&
			video.ID == videoID &&
			(video.Type == "short_video" || !clipOnly && video.Type == "video") &&
			(video.Processing == 0 || video.Type == "short_video" && video.Processing == 1) &&
			video.ContentRestricted == 0 &&
			video.ContentRestrictedMessage == "" &&
			(video.CanPlay == nil || bool(*video.CanPlay)) &&
			(video.Restriction == nil ||
				(video.Restriction.CanPlay != nil && bool(*video.Restriction.CanPlay))) {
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

func (c *Client) SnapshotAutoWallPost(ctx context.Context, groupID, postID, videoID int64, after time.Time) (string, error) {
	post, err := c.ReadAutoWallPost(ctx, groupID, postID)
	if err != nil {
		return "", err
	}

	if post == nil || post.PostSource.Type != "api" || int64(post.FromID) != -groupID ||
		!time.Unix(int64(post.Date), 0).After(after) {
		return "", errors.New("VK did not confirm the mapped wall post")
	}

	found := false
	var media []string

	for _, attachment := range post.Attachments {
		var ownerID, id int64

		switch attachment.Type {
		case "video":
			ownerID = int64(attachment.Video.OwnerID)
			id = int64(attachment.Video.ID)
			if ownerID == -groupID && id == videoID {
				found = true
			}
		case "photo":
			ownerID = int64(attachment.Photo.OwnerID)
			id = int64(attachment.Photo.ID)
		case "doc":
			ownerID = int64(attachment.Doc.OwnerID)
			id = int64(attachment.Doc.ID)
		case "audio":
			ownerID = int64(attachment.Audio.OwnerID)
			id = int64(attachment.Audio.ID)
		case "poll":
			ownerID = int64(attachment.Poll.OwnerID)
			id = int64(attachment.Poll.ID)
		default:
			return "", errors.New("unrecognized VK wall post attachment")
		}

		if ownerID == 0 || id <= 0 {
			return "", errors.New("invalid VK wall post attachment")
		}

		media = append(media, fmt.Sprintf("%s%d_%d", attachment.Type, ownerID, id))
	}

	if !found {
		return "", errors.New("the mapped wall post does not contain the exact video")
	}

	type comment struct {
		ID, Reply int
		Text      string
		Media     []string
	}
	var comments []comment
	seen := map[int]bool{}
	response, err := c.api.WallGetComments(api.Params{
		"owner_id": -groupID, "post_id": postID, "count": 100, "thread_items_count": 10,
	}.WithContext(ctx))
	if err != nil {
		return "", err
	}

	for _, root := range response.Items {
		if root.Thread.Count != len(root.Thread.Items) {
			return "", errors.New("incomplete VK wall comment thread")
		}

		for _, item := range slices.Concat([]object.WallWallComment{root}, root.Thread.Items) {
			if item.ID <= 0 || seen[item.ID] || bool(item.Deleted) ||
				item.PostID != 0 && int64(item.PostID) != postID {
				return "", errors.New("ambiguous VK wall comment snapshot")
			}

			seen[item.ID] = true
			entry := comment{ID: item.ID, Reply: item.ReplyToComment, Text: item.Text}
			for _, attachment := range nativeCommentAttachments(item) {
				ref := visibleCommentAttachment(attachment)
				if ref == "" {
					return "", errors.New("unrecognized VK wall comment attachment")
				}
				entry.Media = append(entry.Media, ref)
			}
			comments = append(comments, entry)
		}
	}

	if len(comments) != post.Comments.Count || response.Count > len(comments) {
		return "", errors.New("incomplete VK wall comment snapshot")
	}

	slices.SortFunc(comments, func(a, b comment) int { return a.ID - b.ID })

	data, err := json.Marshal([]any{post.ID, post.Date, post.Text, media, comments})
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}
