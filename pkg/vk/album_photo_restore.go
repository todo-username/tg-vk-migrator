package vk

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// RestoreWallPhotoOrder проверяет закрытый список фото и меняет только порядок и состав вложений.
func (c *Client) RestoreWallPhotoOrder(ctx context.Context, groupID, postID int64, carousel bool, previous, desired []string) error {
	for i, photo := range desired {
		if !sameWallPhoto(photo, photo) || slices.ContainsFunc(desired[:i], func(other string) bool { return sameWallPhoto(photo, other) }) {
			return fmt.Errorf("%w: invalid or repeated photo receipt", ErrLinkRepairConflict)
		}
	}

	before, err := c.readLinkRepairSnapshot(ctx, groupID, postID, 0)
	if err != nil {
		return err
	}

	if len(desired) > 0 && slices.EqualFunc(before.attachments, desired, sameWallPhoto) {
		return nil
	}

	if !slices.EqualFunc(before.attachments, previous, sameWallPhoto) {
		return fmt.Errorf("%w: wall album differs from saved photo receipts", ErrLinkRepairConflict)
	}

	if len(desired) == 0 {
		return nil
	}

	// Ключи уже опубликованных фото берём из текущей записи VK.
	attachments := slices.Clone(desired)
	for i, photo := range attachments {
		for _, current := range before.attachments {
			if sameWallPhoto(photo, current) {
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
		!slices.Equal(after.parents, before.parents) || !slices.EqualFunc(after.attachments, desired, sameWallPhoto) {
		return fmt.Errorf("%w: VK did not confirm the requested album and unchanged text and reply", ErrLinkRepairConflict)
	}

	return nil
}

func sameWallPhoto(a, b string) bool {
	identity := func(ref string) string {
		parts := strings.SplitN(ref, "_", 3)
		if len(parts) < 2 {
			return ""
		}

		return parts[0] + "_" + parts[1]
	}

	id := identity(a)

	return strings.HasPrefix(id, "photo") && repairAttachmentID.MatchString(id) && id == identity(b)
}
