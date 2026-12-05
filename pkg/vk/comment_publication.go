package vk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/object"
)

// ErrCommentPublicationConflict means that the target or existing content
// cannot be reconciled with the requested operation.
var ErrCommentPublicationConflict = errors.New("VK comment publication conflicts with the requested target")

// ErrCommentAttachmentsMissing means the target comment was found, but it
// does not contain every expected attachment.
var ErrCommentAttachmentsMissing = errors.New("VK comment is missing expected attachments")

// VerifyComment verifies the target and attachment identities by an independent read.
func (c *Client) VerifyComment(ctx context.Context, groupID, postID, commentID int64, expected ...string) error {
	item, err := c.readComment(ctx, groupID, postID, commentID)
	if err != nil {
		return err
	}
	matches, err := c.commentAttachmentsMatch(ctx, groupID, item, expected)
	if err != nil {
		return err
	}
	if matches {
		return nil
	}
	return fmt.Errorf("%w: comment %d", ErrCommentAttachmentsMissing, commentID)
}

// RestoreCommentAttachments edits only the known version of the comment.
// A previous attempt can have succeeded even if its response was lost.
func (c *Client) RestoreCommentAttachments(ctx context.Context, groupID, postID, commentID int64, previousText, text string, attachments ...string) error {
	item, err := c.readComment(ctx, groupID, postID, commentID)
	if err != nil {
		return err
	}
	if item.Text == text {
		matches, err := c.commentAttachmentsMatch(ctx, groupID, item, attachments)
		if err != nil || matches {
			return err
		}
	}
	if item.Text != previousText && item.Text != text {
		return fmt.Errorf("%w: text of comment %d has changed", ErrCommentPublicationConflict, commentID)
	}
	for _, existing := range item.Attachments {
		if isCommentLinkPreview(item, existing) {
			// VK can generate previews for links present in the text.
			continue
		}
		if !slices.ContainsFunc(attachments, func(expected string) bool {
			return commentAttachmentIdentity(expected) == visibleCommentAttachment(existing)
		}) {
			return fmt.Errorf("%w: comment %d has unexpected attachments", ErrCommentPublicationConflict, commentID)
		}
	}
	if err := c.EditComment(ctx, groupID, commentID, text, attachments...); err != nil {
		return err
	}
	edited, err := c.readComment(ctx, groupID, postID, commentID)
	if err != nil {
		return err
	}
	matches, err := c.commentAttachmentsMatch(ctx, groupID, edited, attachments)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%w: comment %d", ErrCommentAttachmentsMissing, commentID)
	}
	if edited.Text != text {
		return fmt.Errorf("VK did not confirm updated text for comment %d", commentID)
	}
	return nil
}

func isCommentLinkPreview(item object.WallWallComment, attachment object.WallCommentAttachment) bool {
	return attachment.Type == "link" && attachment.Link.URL != "" && strings.Contains(item.Text, attachment.Link.URL)
}

func (c *Client) commentAttachmentsMatch(ctx context.Context, groupID int64, item object.WallWallComment, expected []string) (bool, error) {
	if hasCommentAttachments(item, expected) {
		return true, nil
	}
	return c.verifyCommentPhotoCopies(ctx, groupID, item, expected)
}

func hasCommentAttachments(item object.WallWallComment, expected []string) bool {
	if len(expected) == 0 {
		return true
	}
	if len(expected) > len(item.Attachments) {
		return false
	}
	available := make(map[string]int, len(item.Attachments))
	for _, attachment := range item.Attachments {
		available[visibleCommentAttachment(attachment)]++
	}
	for _, attachment := range expected {
		id := commentAttachmentIdentity(attachment)
		if available[id] == 0 {
			return false
		}
		available[id]--
	}
	return true
}

func commentAttachmentIdentity(attachment string) string {
	owner, rest, ok := strings.Cut(attachment, "_")
	if !ok {
		return attachment
	}
	id, _, _ := strings.Cut(rest, "_")
	if clip, ok := strings.CutPrefix(owner, "clip"); ok {
		owner = "video" + clip
	}
	return owner + "_" + id
}

func visibleCommentAttachment(attachment object.WallCommentAttachment) string {
	switch attachment.Type {
	case "video", "clip":
		return fmt.Sprintf("video%d_%d", attachment.Video.OwnerID, attachment.Video.ID)
	case "photo":
		return fmt.Sprintf("photo%d_%d", attachment.Photo.OwnerID, attachment.Photo.ID)
	case "doc":
		return fmt.Sprintf("doc%d_%d", attachment.Doc.OwnerID, attachment.Doc.ID)
	case "audio":
		return fmt.Sprintf("audio%d_%d", attachment.Audio.OwnerID, attachment.Audio.ID)
	default:
		return ""
	}
}

func (c *Client) readComment(ctx context.Context, groupID, postID, commentID int64) (object.WallWallComment, error) {
	response, err := c.api.WallGetComment(api.Params{
		"owner_id": -groupID, "comment_id": commentID,
	}.WithContext(ctx))
	if errors.Is(err, api.ErrNotFound) {
		return object.WallWallComment{}, fmt.Errorf("VK reports comment %d not found: %w", commentID, err)
	}
	if err != nil {
		return object.WallWallComment{}, fmt.Errorf("read VK comment %d: %w", commentID, err)
	}
	for _, item := range response.Items {
		if int64(item.ID) != commentID {
			continue
		}
		if bool(item.Deleted) {
			return object.WallWallComment{}, fmt.Errorf("%w: comment %d is deleted", ErrCommentPublicationConflict, commentID)
		}
		if item.PostID != 0 && int64(item.PostID) != postID ||
			item.OwnerID != 0 && int64(item.OwnerID) != -groupID ||
			item.PostOwnerID != 0 && int64(item.PostOwnerID) != -groupID {
			return object.WallWallComment{}, fmt.Errorf("%w: comment %d reports post_id=%d owner_id=%d post_owner_id=%d",
				ErrCommentPublicationConflict, commentID, item.PostID, item.OwnerID, item.PostOwnerID)
		}
		if int64(item.PostID) == postID {
			return item, nil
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
			return object.WallWallComment{}, fmt.Errorf("find VK comment %d in post %d: %w", commentID, postID, err)
		}
		for _, match := range scoped.Items {
			if int64(match.ID) != commentID {
				continue
			}
			if bool(match.Deleted) || match.PostID != 0 && int64(match.PostID) != postID ||
				match.OwnerID != 0 && int64(match.OwnerID) != -groupID ||
				match.PostOwnerID != 0 && int64(match.PostOwnerID) != -groupID {
				return object.WallWallComment{}, fmt.Errorf("%w: scoped result disagrees for comment %d", ErrCommentPublicationConflict, commentID)
			}
			// The scoped lookup confirms the target. Keep the text and
			// attachments from the same wall.getComment snapshot.
			return item, nil
		}
		return object.WallWallComment{}, fmt.Errorf("VK did not confirm comment %d in post %d", commentID, postID)
	}
	return object.WallWallComment{}, fmt.Errorf("VK comment %d is not visible in the read response", commentID)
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
