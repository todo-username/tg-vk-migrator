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
	"github.com/telegram-vk-migrator/internal/domain"
)

// ErrCommentPublicationConflict означает, что назначение или текущее содержимое несовместимо с запрошенной операцией.
var ErrCommentPublicationConflict = errors.New("VK comment publication conflicts with the requested target")

// ErrCommentAttachmentsMissing означает, что фактический состав комментария не совпал с ожидаемым.
var ErrCommentAttachmentsMissing = errors.New("VK comment is missing expected attachments")

// ErrCommentPhotoUnverified означает, что опубликованное фото не удалось связать с загрузкой.
// Перезаписывать комментарий при этом нельзя.
var ErrCommentPhotoUnverified = errors.New("VK comment photo correspondence is unverified")

type commentRestoreEditKey struct{}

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

	editAttachments := attachments
	copyPosition := -1
	if err != nil {
		if !errors.Is(err, ErrCommentAttachmentsMissing) {
			return err
		}

		// Восстанавливаем вложения только для строгого упорядоченного подмножества известных вложений.
		// Неожиданные, переставленные или неопознанные копии исключают правку.
		position, copyRef, err := c.restorableCommentCopy(ctx, groupID, item, attachments)
		if err != nil {
			return err
		}

		if position >= 0 {
			// Пока сверялись отпечатки, пользователь мог изменить комментарий.
			current, err := c.readComment(ctx, groupID, postID, commentID)
			if err != nil {
				return err
			}

			before, now := nativeCommentAttachments(item), nativeCommentAttachments(current)
			if current.Text != item.Text || current.FromID != item.FromID ||
				current.ReplyToComment != item.ReplyToComment || current.ReplyToUser != item.ReplyToUser ||
				!slices.Equal(current.ParentsStack, item.ParentsStack) || len(now) != 1 ||
				visibleCommentAttachment(now[0]) != visibleCommentAttachment(before[0]) ||
				now[0].Photo.AccessKey != before[0].Photo.AccessKey || now[0].Photo.AlbumID != before[0].Photo.AlbumID {
				return fmt.Errorf("%w: comment %d changed during photo verification", ErrCommentPublicationConflict, commentID)
			}

			copyPosition = position
			editAttachments = slices.Clone(attachments)
			editAttachments[position] = copyRef
		}
	}

	// После отказа VK новая попытка должна заново сверить комментарий.
	editCtx := context.WithValue(ctx, commentRestoreEditKey{}, true)
	if err := c.EditComment(editCtx, groupID, commentID, text, editAttachments...); err != nil {
		return err
	}

	edited, err := c.readComment(ctx, groupID, postID, commentID)
	if err != nil {
		return err
	}

	if err := c.verifyCommentAttachments(ctx, groupID, edited, attachments); err != nil {
		return err
	}

	if copyPosition >= 0 && visibleCommentAttachment(nativeCommentAttachments(edited)[copyPosition]) != commentAttachmentIdentity(editAttachments[copyPosition]) {
		return fmt.Errorf("%w: VK changed the surviving photo in comment %d", ErrCommentPublicationConflict, commentID)
	}

	if edited.Text != text || edited.ReplyToComment != item.ReplyToComment || edited.ReplyToUser != item.ReplyToUser ||
		!slices.Equal(edited.ParentsStack, item.ParentsStack) {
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

func (c *Client) restorableCommentCopy(ctx context.Context, groupID int64, item object.WallWallComment, expected []string) (int, string, error) {
	actual := nativeCommentAttachments(item)
	if len(actual) == 0 && len(expected) > 0 {
		return -1, "", nil
	}

	conflict := fmt.Errorf("%w: comment %d has unexpected attachments", ErrCommentPublicationConflict, item.ID)

	// В части не более двух вложений.
	// Если осталось одно, перед восстановлением всей части нужно подтвердить его однозначное соответствие.
	if len(actual) != 1 || len(expected) != 2 || commentAttachmentIdentity(expected[0]) == commentAttachmentIdentity(expected[1]) {
		return -1, "", conflict
	}

	id := visibleCommentAttachment(actual[0])
	for _, attachment := range expected {
		if id == commentAttachmentIdentity(attachment) {
			return -1, "", nil
		}
	}

	photo := actual[0].Photo
	if actual[0].Type != "photo" || int64(item.FromID) != -groupID ||
		int64(photo.OwnerID) != -groupID || photo.AlbumID != -8 || photo.ID <= 0 {
		return -1, "", conflict
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	position, err := c.restorableCommentPhotoPosition(ctx, groupID, item, photo, expected)
	if err != nil {
		return -1, "", err
	}

	if err := ctx.Err(); err != nil {
		return -1, "", err
	}

	// Доступность второй квитанции проверяем до записи, чтобы при отказе VK сохранить оставшуюся копию.
	missing := expected[1-position]
	if strings.HasPrefix(missing, "photo") {
		keyed := keyedCommentPhotos(ctx, []string{missing})[0]
		source := commentAttachmentIdentity(missing)
		key := strings.TrimPrefix(strings.TrimPrefix(keyed, source), "_")
		if _, ok := c.lookupCommentPhoto(ctx, source, key); !ok {
			return -1, "", fmt.Errorf("%w: saved photo for comment %d is unavailable", ErrCommentPhotoUnverified, item.ID)
		}
	}

	if key := photo.AccessKey; key != "" {
		if !photoAccessKey.MatchString(key) {
			return -1, "", conflict
		}

		id += "_" + key
	}

	return position, id, nil
}

func (c *Client) restorableCommentPhotoPosition(ctx context.Context, groupID int64, item object.WallWallComment, photo object.PhotosPhoto, expected []string) (int, error) {
	firstPhoto, secondPhoto := strings.HasPrefix(expected[0], "photo"), strings.HasPrefix(expected[1], "photo")
	if !firstPhoto && !secondPhoto {
		return -1, fmt.Errorf("%w: unexpected photo in comment %d", ErrCommentPublicationConflict, item.ID)
	}

	if firstPhoto != secondPhoto {
		position := 0
		if secondPhoto {
			position = 1
		}

		return position, c.verifyCommentAttachments(ctx, groupID, item, expected[position:position+1])
	}

	// Сверяем один и тот же полноразмерный растр копии с обеими сохранёнными квитанциями.
	// Без эталона для одной из позиций нельзя исключить неоднозначность.
	actual := c.photoFingerprints(ctx, fullSizeRenditions(photo))
	receipts := commentPhotoReceipts(ctx)
	var matches [2]bool
	for i, ref := range expected {
		receipt := receipts[commentAttachmentIdentity(ref)]
		if len(receipt.FullSize) == 0 && receipt.Upload.RasterV2 == "" {
			return -1, fmt.Errorf("%w: no saved photo evidence at position %d in comment %d", ErrCommentPhotoUnverified, i+1, item.ID)
		}

		matches[i] = fingerprintsMatch(receipt.FullSize, actual) || fingerprintsMatch([]domain.PhotoFingerprint{receipt.Upload}, actual)
	}

	if matches[0] == matches[1] {
		return -1, fmt.Errorf("%w: no unique evidence for the surviving photo in comment %d", ErrCommentPhotoUnverified, item.ID)
	}
	if matches[0] {
		return 0, nil
	}

	return 1, nil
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
