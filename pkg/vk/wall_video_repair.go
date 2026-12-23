package vk

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// ReadWallVideoSlot сверяет остальные вложения и возвращает точную квитанцию указанной позиции.
func (c *Client) ReadWallVideoSlot(ctx context.Context, groupID, postID int64, expected []string, position int) (string, bool, error) {
	before, err := c.readWallVideoSlot(ctx, groupID, postID, expected, position)
	if err != nil {
		return "", false, err
	}

	ref := before.attachments[position]
	if WallVideoIdentity(ref) == ref && WallVideoIdentity(expected[position]) == ref {
		ref = expected[position]
	}

	return ref, bool(before.post.CanEdit), nil
}

func (c *Client) readWallVideoSlot(ctx context.Context, groupID, postID int64, expected []string, position int) (linkRepairSnapshot, error) {
	if position < 0 || position >= len(expected) {
		return linkRepairSnapshot{}, ErrLinkRepairStateConflict
	}

	snapshot, err := c.readLinkRepairSnapshot(ctx, groupID, postID, 0)
	if err != nil {
		return linkRepairSnapshot{}, err
	}
	if len(snapshot.attachments) != len(expected) || WallVideoIdentity(snapshot.attachments[position]) == "" {
		return linkRepairSnapshot{}, ErrLinkRepairStateConflict
	}

	refs := slices.Clone(expected)
	refs[position] = snapshot.attachments[position]
	if err := c.verifyRepairAttachments(ctx, groupID, snapshot, refs); err != nil {
		return linkRepairSnapshot{}, err
	}

	return snapshot, nil
}

// ReplaceWallVideo меняет одну известную позицию после сверки поста и подтверждает результат повторным чтением.
func (c *Client) ReplaceWallVideo(ctx context.Context, groupID, postID int64, expected []string, position int, previous, replacement string, carousel bool) error {
	oldID, newID := WallVideoIdentity(previous), WallVideoIdentity(replacement)
	if oldID == "" || newID == "" {
		return ErrLinkRepairStateConflict
	}

	before, err := c.readWallVideoSlot(ctx, groupID, postID, expected, position)
	if err != nil {
		return err
	}

	current := WallVideoIdentity(before.attachments[position])
	if current == newID {
		return nil
	}
	if !bool(before.post.CanEdit) || current != oldID || slices.ContainsFunc(before.attachments, func(ref string) bool { return WallVideoIdentity(ref) == newID }) {
		return ErrLinkRepairStateConflict
	}

	desired := slices.Clone(before.attachments)
	for i, ref := range desired {
		if repairIdentity(ref) == ref && repairIdentity(expected[i]) == ref && strings.HasPrefix(expected[i], ref+"_") {
			desired[i] = expected[i]
		}
	}
	desired[position] = replacement
	if err := c.EditPostText(ctx, groupID, postID, before.text, desired, carousel); err != nil {
		return err
	}

	after, err := c.readLinkRepairSnapshot(ctx, groupID, postID, 0)
	if err != nil {
		return err
	}

	types := slices.Clone(before.types)
	if after.text != before.text || after.reply != before.reply || after.replyOwner != before.replyOwner ||
		!slices.Equal(after.parents, before.parents) || len(after.types) != len(types) {
		return fmt.Errorf("%w: VK did not confirm unchanged text, reply and attachment count", ErrLinkRepairConflict)
	}
	// VK может классифицировать новое видео как клип.
	types[position] = after.types[position]
	if !slices.Equal(after.types, types) || (types[position] != "video" && types[position] != "clip") {
		return ErrLinkRepairStateConflict
	}

	// Проверяем новые копии фотографий относительно исходных квитанций БД.
	desired = slices.Clone(expected)
	desired[position] = replacement

	return c.verifyRepairAttachments(ctx, groupID, after, desired)
}
