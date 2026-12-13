package vk

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/SevereCloud/vksdk/v3/object"
)

var ErrLinkRepairConflict = errors.New("VK publication conflicts with the expected link repair state")

var ErrLinkRepairStateConflict = fmt.Errorf("%w: attachments or reply differ from the approved dry-run", ErrLinkRepairConflict)

var ErrLinkRepairTextConflict = fmt.Errorf("%w: current VK text differs from expected text", ErrLinkRepairConflict)

var ErrHistoricalCommentEditUnavailable = errors.New("VK comment editability is not confirmed")

type historicalCommentEditabilityKey struct{}

// WithHistoricalCommentEditability требует подтверждения доступности исторической правки.
func WithHistoricalCommentEditability(ctx context.Context) context.Context {
	return context.WithValue(ctx, historicalCommentEditabilityKey{}, true)
}

type linkRepairSnapshot struct {
	canEdit     bool
	comment     *object.WallWallComment
	post        *object.WallWallpost
	text        string
	attachments []string
	types       []string
	reply       int
	replyOwner  int
	parents     []int
}

// RepairPublishedText проверяет исходный текст, сохраняет вложения и подтверждает правку чтением VK.
func (c *Client) RepairPublishedText(ctx context.Context, groupID, postID, commentID int64, previous, desired, expectedState string, carousel, apply bool) (string, bool, error) {
	before, err := c.readLinkRepairSnapshot(ctx, groupID, postID, commentID)
	if err != nil {
		return "", false, err
	}

	// Старые планы и журналы проверяем без преобразования исходного хеша.
	state := before.state(groupID, postID, commentID, previous, desired, carousel)
	expected := before.attachments
	if expectedState == "" || strings.HasPrefix(expectedState, "v2:") {
		expected, err = before.repairIdentities(expectedState)
		if err != nil {
			return "", false, err
		}

		state = before.identityState(groupID, postID, commentID, previous, desired, carousel, expected)
	}

	if (apply || expectedState != "") && expectedState != state {
		return "", false, ErrLinkRepairStateConflict
	}

	if err := c.verifyRepairAttachments(ctx, groupID, before, expected); err != nil {
		return "", false, err
	}

	if before.text == desired {
		return state, false, nil
	}

	if before.text != previous {
		return "", false, ErrLinkRepairTextConflict
	}

	if !apply {
		return state, true, nil
	}

	if err := ctx.Err(); err != nil {
		return "", false, err
	}

	if required, _ := ctx.Value(historicalCommentEditabilityKey{}).(bool); required && commentID > 0 && !before.canEdit {
		return "", false, ErrHistoricalCommentEditUnavailable
	}

	if commentID == 0 {
		err = c.EditPostText(ctx, groupID, postID, desired, before.attachments, carousel)
	} else {
		err = c.EditComment(ctx, groupID, commentID, desired, before.attachments...)
	}

	if err != nil {
		return "", false, err
	}

	after, err := c.readLinkRepairSnapshot(ctx, groupID, postID, commentID)
	if err != nil {
		return "", false, err
	}

	if after.text != desired || before.reply != after.reply || before.replyOwner != after.replyOwner ||
		!slices.Equal(before.parents, after.parents) || !slices.Equal(before.types, after.types) {
		return "", false, errors.New("VK did not confirm the requested text with unchanged attachments and reply")
	}

	// Если исходный снимок ещё доступен по тому же ID, используем его ключ только для чтения.
	for i, ref := range before.attachments {
		if repairIdentity(ref) == expected[i] {
			expected[i] = ref
		}
	}

	if err := c.verifyRepairAttachments(ctx, groupID, after, expected); err != nil {
		// После отправки сохраняем неопределённый результат для штатной сверки журнала.
		return "", false, errors.New("VK did not confirm the requested attachments")
	}

	return state, true, nil
}

// ReadPublishedLinkText читает текст существующей записи с проверкой её назначения.
func (c *Client) ReadPublishedLinkText(ctx context.Context, groupID, postID, commentID int64) (string, error) {
	if commentID > 0 {
		item, err := c.readComment(ctx, groupID, postID, commentID)

		return item.Text, err
	}

	item, err := c.ReadAutoWallPost(ctx, groupID, postID)
	if err != nil {
		return "", err
	}

	if item == nil {
		return "", errors.New("VK post is missing")
	}

	return item.Text, nil
}

// ReadCommentPhotoRestoreState привязывает операцию к тексту и reply, которые должны пережить правку вложений.
func (c *Client) ReadCommentPhotoRestoreState(ctx context.Context, groupID, postID, commentID int64) (string, string, error) {
	before, err := c.readLinkRepairSnapshot(ctx, groupID, postID, commentID)
	if err != nil {
		return "", "", err
	}

	before.attachments = nil

	return before.text, before.state(groupID, postID, commentID, before.text, before.text, false), nil
}

func (snapshot linkRepairSnapshot) state(groupID, postID, commentID int64, previous, desired string, carousel bool) string {
	data := fmt.Sprintf("%d/%d/%d/%t/%q/%q/%d/%d/%v/%q", groupID, postID, commentID, carousel, previous, desired,
		snapshot.replyOwner, snapshot.reply, snapshot.parents, snapshot.attachments)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

func (c *Client) readLinkRepairSnapshot(ctx context.Context, groupID, postID, commentID int64) (linkRepairSnapshot, error) {
	if commentID > 0 {
		item, err := c.readCommentWithEditability(ctx, groupID, postID, commentID)
		if err != nil {
			return linkRepairSnapshot{}, err
		}
		snapshot := linkRepairSnapshot{comment: &item.WallWallComment, canEdit: bool(item.CanEdit), text: item.Text, reply: item.ReplyToComment, parents: item.ParentsStack}
		for _, attachment := range nativeCommentAttachments(item.WallWallComment) {
			snapshot.types = append(snapshot.types, attachment.Type)
			var key string
			switch attachment.Type {
			case "photo":
				key = attachment.Photo.AccessKey
			case "video", "clip":
				key = attachment.Video.AccessKey
			case "doc":
				key = attachment.Doc.AccessKey
			case "audio":
				key = attachment.Audio.AccessKey
			}
			ref, err := repairAttachmentRef(visibleCommentAttachment(attachment), key)
			if err != nil {
				return linkRepairSnapshot{}, fmt.Errorf("comment attachment %q: %w", attachment.Type, err)
			}
			snapshot.attachments = append(snapshot.attachments, ref)
		}
		return snapshot, nil
	}

	item, err := c.ReadAutoWallPost(ctx, groupID, postID)
	if err != nil {
		return linkRepairSnapshot{}, err
	}
	if item == nil {
		return linkRepairSnapshot{}, errors.New("VK post is missing")
	}
	snapshot := linkRepairSnapshot{post: item, text: item.Text, reply: item.ReplyPostID, replyOwner: item.ReplyOwnerID, parents: item.ParentsStack}
	for _, attachment := range item.Attachments {
		snapshot.types = append(snapshot.types, attachment.Type)
		var identity, key string
		switch attachment.Type {
		case "photo":
			identity, key = attachment.Photo.ToAttachment(), attachment.Photo.AccessKey
		case "video", "clip":
			identity, key = attachment.Video.ToAttachment(), attachment.Video.AccessKey
		case "doc":
			identity, key = attachment.Doc.ToAttachment(), attachment.Doc.AccessKey
		case "audio":
			identity, key = attachment.Audio.ToAttachment(), attachment.Audio.AccessKey
			if key == "" {
				key = attachment.AccessKey
			}
		case "poll":
			identity = attachment.Poll.ToAttachment()
		case "link":
			if attachment.Link.URL == "" {
				return linkRepairSnapshot{}, fmt.Errorf("%w: VK returned an empty link attachment", ErrLinkRepairConflict)
			}
			snapshot.attachments = append(snapshot.attachments, attachment.Link.URL)
			continue
		}
		ref, err := repairAttachmentRef(identity, key)
		if err != nil {
			return linkRepairSnapshot{}, fmt.Errorf("post attachment %q: %w", attachment.Type, err)
		}
		snapshot.attachments = append(snapshot.attachments, ref)
	}
	return snapshot, nil
}

var repairAttachmentID = regexp.MustCompile(`^(photo|video|doc|audio|poll)-?[1-9][0-9]*_[1-9][0-9]*$`)

func repairAttachmentRef(identity, key string) (string, error) {
	if !repairAttachmentID.MatchString(identity) {
		return "", fmt.Errorf("%w: unsupported or incomplete VK attachment", ErrLinkRepairConflict)
	}
	if key != "" {
		return identity + "_" + key, nil
	}
	return identity, nil
}
