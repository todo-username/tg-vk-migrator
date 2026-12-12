package service

import (
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestPostReplyTargetsDeduplicateAlbumMembers(t *testing.T) {
	external := domain.TelegramMessageRef{ChannelID: 8, MessageID: 21}
	internal := domain.TelegramMessageRef{ChannelID: 8, MessageID: 30}
	group := []telegram.Message{
		{MessageID: 30, ChannelReply: external},
		{MessageID: 31, ChannelReply: external},
		{MessageID: 32, ChannelReply: internal},
	}

	got := postReplyTargets(8, group)

	if len(got) != 1 || got[0] != external {
		t.Fatalf("targets = %+v, want only %+v", got, external)
	}
}

func TestRewritePostLinksPreservesExactTelegramTargets(t *testing.T) {
	const text = "https://t.me/channel/70?single https://t.me/c/8/21?single https://t.me/channel/30?comment=122 " +
		"https://t.me/channel/31?thread=125 https://t.me/channel/33?single&t=5 https://t.me/channel/32"
	calls := 0

	got, unresolved, err := replaceTelegramLinks(text, true, func(raw string) (string, bool, error) {
		ref := parseTelegramPostLink(raw)
		if ref.messageID <= 0 {
			return "", false, nil
		}
		calls++
		if ref.messageID == 70 {
			return "https://vk.ru/wall-7_707", false, nil
		}
		if ref.messageID == 21 {
			return "", true, nil
		}
		if ref.messageID != 32 {
			t.Errorf("rewrote precise link with message ID %d", ref.messageID)
		}
		return "https://vk.ru/wall-7_9", false, nil
	})

	const want = "https://vk.ru/wall-7_707 https://t.me/c/8/21?single https://t.me/channel/30?comment=122 " +
		"https://t.me/channel/31?thread=125 https://t.me/channel/33?single&t=5 https://vk.ru/wall-7_9"
	if err != nil || !unresolved || calls != 3 || got != want {
		t.Fatalf("text = %q, unresolved = %v, calls = %d, err = %v", got, unresolved, calls, err)
	}
}
