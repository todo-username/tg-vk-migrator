package vk

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
)

// ErrCommentPublicationConflict means that VK returned a deleted comment or a
// comment from a different wall or post. It does not authorize a new write.
var ErrCommentPublicationConflict = errors.New("VK comment publication conflicts with the requested target")

// VerifyComment verifies the returned ID using an independent read from VK.
func (c *Client) VerifyComment(ctx context.Context, groupID, postID, commentID int64) error {
	response, err := c.api.WallGetComment(api.Params{
		"owner_id": -groupID, "comment_id": commentID,
	}.WithContext(ctx))
	if errors.Is(err, api.ErrNotFound) {
		return fmt.Errorf("VK reports comment %d not found: %w", commentID, err)
	}
	if err != nil {
		return fmt.Errorf("read VK comment %d: %w", commentID, err)
	}
	for _, item := range response.Items {
		if int64(item.ID) != commentID {
			continue
		}
		if bool(item.Deleted) {
			return fmt.Errorf("%w: comment %d is deleted", ErrCommentPublicationConflict, commentID)
		}
		if item.PostID != 0 && int64(item.PostID) != postID ||
			item.OwnerID != 0 && int64(item.OwnerID) != -groupID ||
			item.PostOwnerID != 0 && int64(item.PostOwnerID) != -groupID {
			return fmt.Errorf("%w: comment %d reports post_id=%d owner_id=%d post_owner_id=%d",
				ErrCommentPublicationConflict, commentID, item.PostID, item.OwnerID, item.PostOwnerID)
		}
		if int64(item.PostID) == postID {
			return nil
		}
		// post_id is optional in wall.getComment. Look up the exact ID
		// in the requested post (and thread, when VK identifies one).
		params := api.Params{"owner_id": -groupID, "post_id": postID, "start_comment_id": commentID, "count": 1}
		if len(item.ParentsStack) > 0 {
			params["comment_id"] = item.ParentsStack[0]
		} else if item.ReplyToComment > 0 {
			params["comment_id"] = item.ReplyToComment
		}
		scoped, err := c.api.WallGetComments(params.WithContext(ctx))
		if err != nil {
			return fmt.Errorf("find VK comment %d in post %d: %w", commentID, postID, err)
		}
		for _, match := range scoped.Items {
			if int64(match.ID) != commentID {
				continue
			}
			if bool(match.Deleted) || match.PostID != 0 && int64(match.PostID) != postID ||
				match.OwnerID != 0 && int64(match.OwnerID) != -groupID ||
				match.PostOwnerID != 0 && int64(match.PostOwnerID) != -groupID {
				return fmt.Errorf("%w: scoped result disagrees for comment %d", ErrCommentPublicationConflict, commentID)
			}
			return nil
		}
		return fmt.Errorf("VK did not confirm comment %d in post %d", commentID, postID)
	}
	return fmt.Errorf("VK comment %d is not visible in the read response", commentID)
}

// commentAPIError uses only trusted descriptions and known field names. VK can
// echo request values (including credentials) in error_msg and request_params.
func commentAPIError(err *api.Error) error {
	if err.Code != api.ErrParam {
		return fmt.Errorf("VK API error %d: %w", err.Code, err.Code)
	}
	msg := strings.ToLower(err.Message)
	var fields []string
	for _, name := range []string{"owner_id", "post_id", "from_group", "reply_to_comment", "guid", "attachments", "message"} {
		if strings.Contains(msg, name) {
			fields = append(fields, name)
		}
	}
	detail := "missing or invalid parameter"
	if len(fields) != 0 {
		detail += "; VK mentioned " + strings.Join(fields, ", ")
	}
	return fmt.Errorf("VK API error %d (%s): %w", err.Code, detail, err.Code)
}
