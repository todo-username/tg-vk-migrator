package service

import (
	"fmt"
	"strings"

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

func (s *MigrationService) postReplyContext(post *domain.Post) string {
	var lines []string
	for _, ref := range post.ReplyTargets {
		line := ""
		if link := s.telegramMessageLink(ref); link != "" {
			line = "Ответ на публикацию: " + link
		}
		lines = append(lines, line)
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
