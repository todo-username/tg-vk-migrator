package service

import (
	"context"
	"fmt"
	"slices"
	"strings"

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

func (s *MigrationService) albumReplyContext(album commentAlbum, parent commentAlbumParent, postTargets map[int]albumReplyTarget) string {
	if parent.messageID != 0 {
		return ""
	}

	for _, item := range album.items {
		if target, ok := postTargets[item.MessageID]; ok {
			label := fmt.Sprintf("Ответ на элемент №%d альбома публикации", target.position)

			if link := s.telegramMessageLink(target.message); link != "" {
				label += ": " + link
			}

			return label
		}
	}

	return ""
}

func commentReplyContext(saved string) string {
	// В ожидающих комментариях может остаться пояснение из прежней версии.
	if rest, ok := strings.CutPrefix(saved, "Ответ на элемент №"); ok {
		if _, suffix, found := strings.Cut(rest, " альбома комментария"); found && (suffix == "" || strings.HasPrefix(suffix, ": ")) {
			return ""
		}
	}

	return saved
}
