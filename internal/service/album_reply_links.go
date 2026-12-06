package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type albumReplyTarget struct {
	position int
	message  domain.TelegramMessageRef
}

func (s *MigrationService) postAlbumReplyTargets(ctx context.Context, post *domain.Post, ids []int, threadID int, replies []telegram.Comment) map[int]albumReplyTarget {
	if post.GroupedID == 0 || len(ids) < 2 {
		return nil
	}
	known := make(map[int]bool, len(replies))
	for _, reply := range replies {
		known[reply.MessageID] = true
	}
	if !slices.ContainsFunc(replies, func(reply telegram.Comment) bool {
		return reply.DiscussionID > 0 && reply.ReplyToID > 0 && !known[reply.ReplyToID]
	}) {
		return nil
	}

	discussion, err := s.tgClient.GetDiscussionAlbum(ctx, post.TelegramChannelID, threadID)
	if err != nil {
		s.log.Warn("Could not read Telegram discussion album", "post_id", post.ID, "error", err)
		return nil
	}
	ordered := slices.Clone(ids)
	slices.Sort(ordered)
	ordered = slices.Compact(ordered)
	targets := make(map[int]albumReplyTarget)
	for _, reply := range replies {
		if reply.DiscussionID != discussion.DiscussionID || known[reply.ReplyToID] {
			continue
		}
		targetID := discussion.Members[reply.ReplyToID]
		if index, found := slices.BinarySearch(ordered, targetID); found && targetID > 0 {
			targets[reply.MessageID] = albumReplyTarget{
				position: index + 1,
				message:  domain.TelegramMessageRef{ChannelID: telegram.RawChannelID(post.TelegramChannelID), MessageID: targetID},
			}
		}
	}
	return targets
}

func commentAlbumReplyTargets(replies []telegram.Comment) map[int]albumReplyTarget {
	targets := make(map[int]albumReplyTarget)
	for _, album := range groupCommentAlbums(replies) {
		if len(album.items) < 2 {
			continue
		}
		for index, item := range album.items {
			targets[item.MessageID] = albumReplyTarget{
				position: index + 1,
				message:  domain.TelegramMessageRef{ChannelID: item.DiscussionID, MessageID: item.MessageID},
			}
		}
	}
	return targets
}

func (s *MigrationService) albumReplyContext(album commentAlbum, parent commentAlbumParent, commentTargets, postTargets map[int]albumReplyTarget) string {
	if parent.messageID != 0 {
		return s.albumReplyLabel("комментария", commentTargets[parent.messageID])
	}
	for _, item := range album.items {
		if target, ok := postTargets[item.MessageID]; ok {
			return s.albumReplyLabel("публикации", target)
		}
	}
	return ""
}

func (s *MigrationService) albumReplyLabel(kind string, target albumReplyTarget) string {
	if target.position <= 0 {
		return ""
	}
	label := fmt.Sprintf("Ответ на элемент №%d альбома %s", target.position, kind)
	if link := s.telegramMessageLink(target.message); link != "" {
		label += ": " + link
	}
	return label
}
