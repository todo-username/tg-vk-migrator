package vk

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// RestoreWallPhotoOrder проверяет порядок фото и видео и возвращает одно фото на исходное место.
func (c *Client) RestoreWallPhotoOrder(ctx context.Context, groupID, postID int64, carousel bool, previous, desired []string) error {
	for _, list := range [][]string{previous, desired} {
		for i, ref := range list {
			if !sameWallAlbumAttachment(ref, ref) || slices.ContainsFunc(list[:i], func(other string) bool { return sameWallAlbumAttachment(ref, other) }) {
				return fmt.Errorf("%w: invalid or repeated album receipt", ErrLinkRepairConflict)
			}
		}
	}

	if len(desired) > 0 && !isSingleWallPhotoInsertion(previous, desired) {
		return fmt.Errorf("%w: expected insertion of one photo without changing other attachments", ErrLinkRepairConflict)
	}

	before, err := c.readLinkRepairSnapshot(ctx, groupID, postID, 0)
	if err != nil {
		return err
	}

	if len(desired) > 0 && slices.EqualFunc(before.attachments, desired, sameWallAlbumAttachment) {
		return nil
	}

	if !slices.EqualFunc(before.attachments, previous, sameWallAlbumAttachment) {
		return fmt.Errorf("%w: wall album differs from saved attachment receipts", ErrLinkRepairConflict)
	}

	if len(desired) == 0 {
		return nil
	}

	// Ключи уже опубликованных вложений берём из текущей записи VK.
	attachments := slices.Clone(desired)
	for i, ref := range attachments {
		for _, current := range before.attachments {
			if sameWallAlbumAttachment(ref, current) {
				attachments[i] = current
				break
			}
		}
	}

	if err := c.EditPostText(ctx, groupID, postID, before.text, attachments, carousel); err != nil {
		return err
	}

	after, err := c.readLinkRepairSnapshot(ctx, groupID, postID, 0)
	if err != nil {
		return err
	}

	if after.text != before.text || after.reply != before.reply || after.replyOwner != before.replyOwner ||
		!slices.Equal(after.parents, before.parents) || !slices.EqualFunc(after.attachments, desired, sameWallAlbumAttachment) {
		return fmt.Errorf("%w: VK did not confirm the requested album and unchanged text and reply", ErrLinkRepairConflict)
	}

	return nil
}

func sameWallAlbumAttachment(a, b string) bool {
	identity := func(ref string) string {
		parts := strings.SplitN(ref, "_", 3)
		if len(parts) < 2 {
			return ""
		}

		return parts[0] + "_" + parts[1]
	}

	id := identity(a)

	return (strings.HasPrefix(id, "photo") || strings.HasPrefix(id, "video")) && repairAttachmentID.MatchString(id) && id == identity(b)
}

func isSingleWallPhotoInsertion(previous, desired []string) bool {
	if len(desired) != len(previous)+1 {
		return false
	}

	i := 0
	for i < len(previous) && sameWallAlbumAttachment(previous[i], desired[i]) {
		i++
	}

	return strings.HasPrefix(desired[i], "photo") && slices.EqualFunc(previous[i:], desired[i+1:], sameWallAlbumAttachment)
}
