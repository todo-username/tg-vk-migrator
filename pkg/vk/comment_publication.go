package vk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/object"
)

// ErrCommentPublicationConflict means that the target or existing content
// cannot be reconciled with the requested operation.
var ErrCommentPublicationConflict = errors.New("VK comment publication conflicts with the requested target")

// ErrCommentAttachmentsMissing means the target comment was found, but it
// does not contain every expected attachment.
var ErrCommentAttachmentsMissing = errors.New("VK comment is missing expected attachments")

// ErrCommentPhotoUnverified means that a published photo could not be tied
// to the upload. It must not be repaired by overwriting the existing comment.
var ErrCommentPhotoUnverified = errors.New("VK comment photo correspondence is unverified")

func (c *Client) VerifyCommentTarget(ctx context.Context, groupID, postID, commentID int64) error {
	_, err := c.readComment(ctx, groupID, postID, commentID)
	return err
}

// VerifyComment verifies the target and the ordered, exact attachment list.
func (c *Client) VerifyComment(ctx context.Context, groupID, postID, commentID int64, expected ...string) error {
	item, err := c.readComment(ctx, groupID, postID, commentID)
	if err != nil {
		return err
	}
	return c.verifyCommentAttachments(ctx, groupID, item, expected)
}

// RestoreCommentAttachments edits only the known version of the comment.
// A previous attempt can have succeeded even if its response was lost.
func (c *Client) RestoreCommentAttachments(ctx context.Context, groupID, postID, commentID int64, previousText, text string, attachments ...string) error {
	item, err := c.readComment(ctx, groupID, postID, commentID)
	if err != nil {
		return err
	}
	if item.Text != previousText && item.Text != text {
		return fmt.Errorf("%w: text of comment %d has changed", ErrCommentPublicationConflict, commentID)
	}
	err = c.verifyCommentAttachments(ctx, groupID, item, attachments)
	if err == nil && item.Text == text {
		return nil
	}
	if err != nil {
		if !errors.Is(err, ErrCommentAttachmentsMissing) {
			return err
		}
		// Only restore a strict ordered subset of known attachments. An
		// unexpected, reordered or unresolved copy must never be overwritten.
		if err := c.verifyRestorableCommentSubset(ctx, groupID, item, attachments); err != nil {
			return err
		}
	}
	if err := c.EditComment(ctx, groupID, commentID, text, attachments...); err != nil {
		return err
	}
	edited, err := c.readComment(ctx, groupID, postID, commentID)
	if err != nil {
		return err
	}
	if err := c.verifyCommentAttachments(ctx, groupID, edited, attachments); err != nil {
		return err
	}
	if edited.Text != text {
		return fmt.Errorf("VK did not confirm updated text for comment %d", commentID)
	}
	return nil
}

func isCommentLinkPreview(item object.WallWallComment, attachment object.WallCommentAttachment) bool {
	return attachment.Type == "link" && attachment.Link.URL != "" && strings.Contains(item.Text, attachment.Link.URL)
}

func nativeCommentAttachments(item object.WallWallComment) []object.WallCommentAttachment {
	var attachments []object.WallCommentAttachment
	for _, attachment := range item.Attachments {
		if !isCommentLinkPreview(item, attachment) {
			attachments = append(attachments, attachment)
		}
	}
	return attachments
}

func (c *Client) verifyRestorableCommentSubset(ctx context.Context, groupID int64, item object.WallWallComment, expected []string) error {
	actual := nativeCommentAttachments(item)
	if len(actual) == 0 && len(expected) > 0 {
		return nil
	}
	// A planned part contains at most two attachments. If one remains,
	// prove its unique correspondence before restoring the complete part.
	if len(actual) == 1 && len(expected) == 2 {
		for _, attachment := range expected {
			if visibleCommentAttachment(actual[0]) == commentAttachmentIdentity(attachment) {
				return nil
			}
		}
		firstPhoto := strings.HasPrefix(expected[0], "photo")
		secondPhoto := strings.HasPrefix(expected[1], "photo")
		if firstPhoto != secondPhoto {
			if firstPhoto {
				return c.verifyCommentAttachments(ctx, groupID, item, expected[:1])
			}
			return c.verifyCommentAttachments(ctx, groupID, item, expected[1:])
		}
	}
	return fmt.Errorf("%w: comment %d has unexpected attachments", ErrCommentPublicationConflict, item.ID)
}

func (c *Client) verifyCommentAttachments(ctx context.Context, groupID int64, item object.WallWallComment, expected []string) error {
	actual := nativeCommentAttachments(item)
	missing := fmt.Errorf("%w: comment %d", ErrCommentAttachmentsMissing, item.ID)
	if len(actual) != len(expected) {
		return missing
	}
	var positions []int
	var photos []object.PhotosPhoto
	seen := make(map[string]bool, len(actual))
	for i, attachment := range actual {
		id := visibleCommentAttachment(attachment)
		if id == "" || seen[id] {
			return missing
		}
		seen[id] = true
		source := commentAttachmentIdentity(expected[i])
		if source == id {
			continue
		}
		if !strings.HasPrefix(source, "photo") || attachment.Type != "photo" ||
			int64(item.FromID) != -groupID || int64(attachment.Photo.OwnerID) != -groupID ||
			attachment.Photo.AlbumID != -8 || attachment.Photo.ID <= 0 {
			return missing
		}
		// A source ID seen in another slot is a permutation, even if the
		// two photos happen to have identical pixels.
		for j, other := range expected {
			if j != i && commentAttachmentIdentity(other) == id {
				return missing
			}
		}
		positions = append(positions, i)
		photos = append(photos, attachment.Photo)
	}
	if len(photos) == 0 {
		return nil
	}
	return c.verifyCommentPhotoCopies(ctx, item, expected, positions, photos)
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

type verifiedReplyParentKey struct{}

type verifiedReplyParent struct {
	id int64
	at time.Time
}

// WithVerifiedReplyParent allows a short retry window for a reply to the
// canonical parent just published and verified by this migration pass.
func WithVerifiedReplyParent(ctx context.Context, id int64, verifiedAt time.Time) context.Context {
	return context.WithValue(ctx, verifiedReplyParentKey{}, verifiedReplyParent{id: id, at: verifiedAt})
}

func (p verifiedReplyParent) recent() bool {
	age := time.Since(p.at)
	return p.id > 0 && age >= 0 && age < 15*time.Second
}

// Only the reply field may be implicated. Inspect error_msg, never the
// request_params echoed by VK, which include fields from successful requests.
func replyParentParameterError(err *api.Error) bool {
	if err.Code != api.ErrParam {
		return false
	}
	fields := strings.FieldsFunc(strings.ToLower(err.Message), func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if !slices.Contains(fields, "reply_to_comment") {
		return false
	}
	for _, name := range []string{"owner_id", "post_id", "from_group", "guid", "attachments", "message"} {
		if slices.Contains(fields, name) {
			return false
		}
	}
	return true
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
