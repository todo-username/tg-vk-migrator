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

// ErrCommentPublicationConflict означает, что назначение или текущее содержимое несовместимо с запрошенной операцией.
var ErrCommentPublicationConflict = errors.New("VK comment publication conflicts with the requested target")

// ErrCommentAttachmentsMissing означает, что в найденном комментарии недостаёт ожидаемых вложений.
var ErrCommentAttachmentsMissing = errors.New("VK comment is missing expected attachments")

// ErrCommentPhotoUnverified означает, что опубликованное фото не удалось связать с загрузкой.
// Перезаписывать комментарий при этом нельзя.
var ErrCommentPhotoUnverified = errors.New("VK comment photo correspondence is unverified")

func (c *Client) VerifyCommentTarget(ctx context.Context, groupID, postID, commentID int64) error {
	_, err := c.readComment(ctx, groupID, postID, commentID)

	return err
}

// VerifyComment проверяет назначение, точный набор и порядок вложений.
func (c *Client) VerifyComment(ctx context.Context, groupID, postID, commentID int64, expected ...string) error {
	item, err := c.readComment(ctx, groupID, postID, commentID)
	if err != nil {
		return err
	}

	return c.verifyCommentAttachments(ctx, groupID, item, expected)
}

// RestoreCommentAttachments редактирует только известную версию комментария.
// Предыдущая попытка могла пройти при потере ответа.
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

		// Восстанавливаем вложения только для строгого упорядоченного подмножества известных вложений.
		// Неожиданные, переставленные или неопознанные копии исключают правку.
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

	if edited.Text != text || edited.ReplyToComment != item.ReplyToComment || !slices.Equal(edited.ParentsStack, item.ParentsStack) {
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

	// В части не более двух вложений.
	// Если осталось одно, перед восстановлением всей части нужно подтвердить его однозначное соответствие.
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

		// Исходный ID на другой позиции означает перестановку даже при одинаковых пикселях двух снимков.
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

type wallCommentWithEditability struct {
	object.WallWallComment
	CanEdit object.BaseBoolInt `json:"can_edit"`
}

func (c *Client) readComment(ctx context.Context, groupID, postID, commentID int64) (object.WallWallComment, error) {
	item, err := c.readCommentWithEditability(ctx, groupID, postID, commentID)

	return item.WallWallComment, err
}

func (c *Client) readCommentWithEditability(ctx context.Context, groupID, postID, commentID int64) (wallCommentWithEditability, error) {
	var response struct {
		Items []wallCommentWithEditability `json:"items"`
	}
	err := c.api.RequestUnmarshal("wall.getComment", &response, api.Params{
		"owner_id": -groupID, "comment_id": commentID,
	}.WithContext(ctx), api.Params{"extended": false})
	if errors.Is(err, api.ErrNotFound) {
		return wallCommentWithEditability{}, fmt.Errorf("VK reports comment %d not found: %w", commentID, err)
	}

	if errors.Is(err, api.ErrAccess) {
		return wallCommentWithEditability{}, fmt.Errorf("read VK comment %d: %w", commentID, errReplyParentAccess)
	}

	if err != nil {
		return wallCommentWithEditability{}, fmt.Errorf("read VK comment %d: %w", commentID, err)
	}

	for _, item := range response.Items {
		if int64(item.ID) != commentID {
			continue
		}

		if item.PostID != 0 && int64(item.PostID) != postID ||
			item.OwnerID != 0 && int64(item.OwnerID) != -groupID ||
			item.PostOwnerID != 0 && int64(item.PostOwnerID) != -groupID {
			return wallCommentWithEditability{}, fmt.Errorf("%w: comment %d reports post_id=%d owner_id=%d post_owner_id=%d",
				ErrCommentPublicationConflict, commentID, item.PostID, item.OwnerID, item.PostOwnerID)
		}

		if bool(item.Deleted) {
			return wallCommentWithEditability{}, fmt.Errorf("%w: comment %d is deleted", errDeletedReplyParent, commentID)
		}

		if int64(item.PostID) == postID {
			return item, nil
		}

		// Поле post_id необязательно в wall.getComment.
		// Ищем точный ID в нужном посте и, если VK указал её, в ветке.
		params := api.Params{"owner_id": -groupID, "post_id": postID, "start_comment_id": commentID, "count": 1}
		if len(item.ParentsStack) > 0 {
			params["comment_id"] = item.ParentsStack[0]
		} else if item.ReplyToComment > 0 {
			params["comment_id"] = item.ReplyToComment
		}

		scoped, err := c.api.WallGetComments(params.WithContext(ctx))
		if err != nil {
			return wallCommentWithEditability{}, fmt.Errorf("find VK comment %d in post %d: %w", commentID, postID, err)
		}

		for _, match := range scoped.Items {
			if int64(match.ID) != commentID {
				continue
			}

			if bool(match.Deleted) || match.PostID != 0 && int64(match.PostID) != postID ||
				match.OwnerID != 0 && int64(match.OwnerID) != -groupID ||
				match.PostOwnerID != 0 && int64(match.PostOwnerID) != -groupID {
				return wallCommentWithEditability{}, fmt.Errorf("%w: scoped result disagrees for comment %d", ErrCommentPublicationConflict, commentID)
			}

			// Поиск в пределах поста подтверждает назначение.
			// Текст и вложения берём из одного ответа wall.getComment.
			return item, nil
		}

		return wallCommentWithEditability{}, fmt.Errorf("VK did not confirm comment %d in post %d", commentID, postID)
	}

	return wallCommentWithEditability{}, fmt.Errorf("VK comment %d is not visible in the read response", commentID)
}

var errReplyParentAccess = fmt.Errorf("VK denied direct access to the comment: %w", api.ErrAccess)
var errDeletedReplyParent = fmt.Errorf("%w: deleted comment", ErrCommentPublicationConflict)
var errReplyParentParameter = fmt.Errorf("VK API error 100 (missing or invalid parameter; VK mentioned reply_to_comment): %w", api.ErrParam)

type deletedReplyFallbackKey struct{}

// WithDeletedReplyFallback передаёт VK ID родителя из сохранённой связи с опубликованным комментарием.
func WithDeletedReplyFallback(ctx context.Context, parentID int64) context.Context {
	return context.WithValue(ctx, deletedReplyFallbackKey{}, parentID)
}

type verifiedReplyParentKey struct{}

type verifiedReplyParent struct {
	id int64
	at time.Time
}

// WithVerifiedReplyParent допускает короткое окно повторов ответа к родителю, опубликованному и проверенному в текущем проходе.
func WithVerifiedReplyParent(ctx context.Context, id int64, verifiedAt time.Time) context.Context {
	return context.WithValue(ctx, verifiedReplyParentKey{}, verifiedReplyParent{id: id, at: verifiedAt})
}

func (p verifiedReplyParent) recent() bool {
	age := time.Since(p.at)

	return p.id > 0 && age >= 0 && age < 15*time.Second
}

// Ошибка должна относиться только к полю ответа.
// Проверяем error_msg, поскольку возвращённые VK request_params могут включать и корректные поля.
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

// commentAPIError использует только доверенные описания и известные имена полей.
// VK может вернуть значения запроса, включая секреты, в error_msg и request_params.
func commentAPIError(err *api.Error) error {
	if replyParentParameterError(err) {
		return errReplyParentParameter
	}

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
