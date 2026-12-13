package vk

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/SevereCloud/vksdk/v3/object"
)

// Ссылки на внешние страницы сохраняем целиком, включая параметры запроса.
func repairIdentity(ref string) string {
	id := commentAttachmentIdentity(ref)
	if repairAttachmentID.MatchString(id) {
		return id
	}

	return ref
}

// В плане нужны исходные ID фотографий для сверки копий после потери ответа.
// Их позиции защищены хешем вместе с остальными вложениями и связями ответа.
func (s linkRepairSnapshot) identityState(group, post, comment int64, previous, desired string, carousel bool, ids []string) string {
	s.attachments = make([]string, len(ids))
	var photos []string
	for i, id := range ids {
		s.attachments[i] = s.types[i] + ":" + id
		if s.types[i] == "photo" {
			photos = append(photos, id)
		}
	}

	return "v2:" + s.state(group, post, comment, previous, desired, carousel) + ":" + strings.Join(photos, ",")
}

func (s linkRepairSnapshot) repairIdentities(state string) ([]string, error) {
	var photos []string
	if state != "" {
		parts := strings.Split(state, ":")
		if len(parts) != 3 {
			return nil, ErrLinkRepairStateConflict
		}

		if parts[2] != "" {
			photos = strings.Split(parts[2], ",")
		}
	}

	ids := make([]string, len(s.attachments))
	for i, ref := range s.attachments {
		id := repairIdentity(ref)
		if s.types[i] == "link" {
			id = ref
		}
		if state != "" && s.types[i] == "photo" {
			if len(photos) == 0 || !strings.HasPrefix(photos[0], "photo") || !repairAttachmentID.MatchString(photos[0]) {
				return nil, ErrLinkRepairStateConflict
			}

			id, photos = photos[0], photos[1:]
		}

		ids[i] = id
	}

	if len(photos) != 0 {
		return nil, ErrLinkRepairStateConflict
	}

	return ids, nil
}

func (c *Client) verifyRepairAttachments(ctx context.Context, groupID int64, s linkRepairSnapshot, expected []string) error {
	if len(s.attachments) != len(expected) {
		return ErrLinkRepairStateConflict
	}

	var positions []int
	var photos []object.PhotosPhoto
	seen := make(map[string]bool)
	for i, ref := range s.attachments {
		if s.types[i] == "link" {
			if ref != expected[i] {
				return ErrLinkRepairStateConflict
			}

			continue
		}

		id := repairIdentity(ref)
		if s.types[i] == "photo" {
			if seen[id] {
				return ErrLinkRepairStateConflict
			}

			seen[id] = true
		}

		if id == repairIdentity(expected[i]) {
			continue
		}

		if !strings.HasPrefix(id, "photo") || !strings.HasPrefix(expected[i], "photo") ||
			!repairAttachmentID.MatchString(id) || !repairAttachmentID.MatchString(repairIdentity(expected[i])) ||
			slices.ContainsFunc(expected, func(other string) bool { return repairIdentity(other) == id }) {
			return ErrLinkRepairStateConflict
		}

		positions = append(positions, i)
		if s.post != nil {
			photo := s.post.Attachments[i].Photo
			if int64(s.post.FromID) != -groupID || int64(photo.OwnerID) != -groupID || photo.AlbumID != -7 || photo.ID <= 0 {
				return ErrLinkRepairStateConflict
			}

			photos = append(photos, photo)
		}
	}

	if len(positions) == 0 {
		return nil
	}

	var err error
	if s.comment != nil {
		err = c.verifyCommentAttachments(ctx, groupID, *s.comment, expected)
	} else {
		err = c.verifyPhotoCopies(ctx, "vk_post_id", s.post.ID, expected, positions, photos)
	}

	if err != nil {
		return fmt.Errorf("%w: %w", ErrLinkRepairStateConflict, err)
	}

	return nil
}

// SingleRepairIdentity ограничивает ручное подтверждение одной квитанцией без ключа доступа.
func SingleRepairIdentity(receipt string) string {
	id := repairIdentity(receipt)
	if strings.Contains(receipt, ",") || !repairAttachmentID.MatchString(id) ||
		(!strings.HasPrefix(id, "photo") && !strings.HasPrefix(id, "doc")) {
		return ""
	}

	return id
}

// PreviewCommentRepair сверяет единственное вложение с квитанцией, а цепочку ответов с проверенной выгрузкой.
func (c *Client) PreviewCommentRepair(ctx context.Context, group, post, comment int64, previous, desired, receipt string,
	reply int, parents []int, carousel bool) (string, bool, error) {
	id := SingleRepairIdentity(receipt)
	if comment <= 0 || id == "" || previous == desired {
		return "", false, ErrLinkRepairStateConflict
	}

	s, err := c.readLinkRepairSnapshot(ctx, group, post, comment)
	if err != nil {
		return "", false, err
	}

	if s.text != previous && s.text != desired {
		return "", false, ErrLinkRepairTextConflict
	}

	if s.reply != reply || !slices.Equal(s.parents, parents) {
		return "", false, ErrLinkRepairStateConflict
	}

	if err := c.verifyRepairAttachments(ctx, group, s, []string{receipt}); err != nil {
		return "", false, err
	}

	return s.identityState(group, post, comment, previous, desired, carousel, []string{id}), s.text == previous, nil
}
