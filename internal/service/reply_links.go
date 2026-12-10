package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func postReplyTargets(channelID int64, group []telegram.Message) []domain.TelegramMessageRef {
	channelID = telegram.RawChannelID(channelID)
	members := make(map[int]bool, len(group))

	for _, message := range group {
		members[message.MessageID] = true
	}

	var targets []domain.TelegramMessageRef
	seen := make(map[domain.TelegramMessageRef]bool)

	for _, message := range group {
		ref := message.ChannelReply
		if ref.ChannelID <= 0 || ref.MessageID <= 0 || seen[ref] || ref.ChannelID == channelID && members[ref.MessageID] {
			continue
		}
		seen[ref] = true
		targets = append(targets, ref)
	}

	return targets
}

func (s *MigrationService) postReplyContext(ctx context.Context, mapping domain.ChannelMapping, post *domain.Post) string {
	if len(post.ReplyTargets) == 0 {
		return ""
	}

	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var lines []string
	seen := make(map[string]bool)
	checked := make(map[string]bool)

	for _, ref := range post.ReplyTargets {
		link := s.telegramMessageLink(ref)
		if target, ok := s.linkTarget(mapping, telegramPostLink{channelID: ref.ChannelID}); ok {
			id, err := s.postRepo.FindPublishedVKPost(lookupCtx, target, ref.MessageID)
			if err != nil {
				s.log.Warn("Could not resolve VK reply target", "post_id", post.ID, "telegram_message_id", ref.MessageID, "error", err)
			} else if id > 0 {
				vkURL := fmt.Sprintf("https://vk.ru/wall-%d_%d", target.VKGroupID, id)
				found, verified := checked[vkURL]

				if !verified {
					found = s.vkClient.CheckWallPost(lookupCtx, target.VKGroupID, id) == nil
					checked[vkURL] = found
				}

				if found {
					link = vkURL
				}
			}
		}

		if link != "" && !seen[link] {
			lines = append(lines, "Ответ на публикацию: "+link)
			seen[link] = true
		}
	}

	return strings.Join(lines, "\n")
}

func (s *MigrationService) telegramMessageLink(ref domain.TelegramMessageRef) string {
	if ref.ChannelID <= 0 || ref.MessageID <= 0 {
		return ""
	}

	if username := s.tgClient.ChannelUsername(ref.ChannelID); username != "" {
		return fmt.Sprintf("https://t.me/%s/%d?single", username, ref.MessageID)
	}

	return fmt.Sprintf("https://t.me/c/%d/%d?single", ref.ChannelID, ref.MessageID)
}

func appendReplyContext(text, replyContext string) string {
	if text == "" {
		return replyContext
	}

	if replyContext == "" {
		return text
	}

	return text + "\n\n" + replyContext
}
