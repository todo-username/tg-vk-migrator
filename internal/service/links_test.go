package service

import (
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"strings"
	"testing"
)

func TestReplaceTelegramPostLinks(t *testing.T) {
	input := "🎬 [сюда] (https://t.me/s/fixture_channel/91?single), t.me/c/4201234501/90! _https://telegram.me/fixture_channel/91_ " +
		"tg://privatepost?channel=4201234501&post=91 https://unrelated.test/t.me/fixture_channel/91 faket.me/fixture_channel/91"
	want := "🎬 [сюда] (https://vk.ru/wall-123_901), t.me/c/4201234501/90! _(https://vk.ru/wall-123_901)_ " +
		"https://vk.ru/wall-123_901 https://unrelated.test/t.me/fixture_channel/91 faket.me/fixture_channel/91"

	got, unresolved, err := replaceTelegramLinks(input, true, func(raw string) (string, bool, error) {
		ref := parseTelegramPostLink(raw)
		if ref.messageID <= 0 {
			return "", false, nil
		}
		if ref.username != "fixture_channel" && ref.channelID != 4201234501 {
			t.Errorf("unexpected post reference: %+v", ref)
		}
		if ref.messageID == 90 {
			return "", true, nil
		}
		if ref.messageID != 91 {
			t.Errorf("unexpected message ID: %d", ref.messageID)
		}
		return "https://vk.ru/wall-123_901", false, nil
	})

	if err != nil || !unresolved || got != want {
		t.Fatalf("text = %q, unresolved = %t, err = %v, want %q and pending link", got, unresolved, err, want)
	}
}

func TestRewriteExternalTelegramLinks(t *testing.T) {
	svc := &MigrationService{tgClient: &MockTGClient{}, cfg: &config.Config{}}
	mapping := domain.ChannelMapping{TelegramChannelID: 123, VKGroupID: 9}
	input := "🎵 https://t.me/musicadistrada_art, t.me/musicadistrada_art/123?single#track! " +
		"Слушать (https://t.me/s/musicadistrada_art/123?comment=22); _https://t.me/other_channel/5_\n" +
		"https://t.me/+token t.me/joinchat/token t.me/share/url?url=x t.me/proxy?server=x " +
		"t.me/example_bot?start=token https://example.com/t.me/musicadistrada_art"
	want := "🎵 @musicadistrada_art, @musicadistrada_art! Слушать (@musicadistrada_art); _@other_channel_\n" +
		"https://t.me/+token t.me/joinchat/token t.me/share/url?url=x t.me/proxy?server=x " +
		"t.me/example_bot?start=token https://example.com/t.me/musicadistrada_art"

	got, pending, err := svc.rewritePostLinks(t.Context(), mapping, input)
	if err != nil || pending || got != want {
		t.Fatalf("got %q pending=%t err=%v, want %q", got, pending, err, want)
	}
	got, pending, err = svc.rewritePublicationText(t.Context(), mapping, got, "Ссылка (t.me/other_channel/10)")
	if err != nil || pending || got != want+"\n\nСсылка (@other_channel)" {
		t.Fatalf("rewriting an already repaired comment: %q, pending=%t, err=%v", got, pending, err)
	}
}

func TestRewriteTelegramChannelProfileUsesMappedUsername(t *testing.T) {
	mapping := domain.ChannelMapping{TelegramChannelID: 123, VKGroupID: 9}
	svc := &MigrationService{tgClient: &MockTGClient{ChannelHasUsernameFunc: func(id int64, username string) bool {
		return id == mapping.TelegramChannelID && strings.EqualFold(username, "current_channel")
	}}, cfg: &config.Config{}}
	const text = "https://t.me/Current_Channel?profile. https://t.me/current_channel/12?comment=22 https://t.me/other_channel/12?comment=22"
	const want = "https://vk.ru/club9. https://t.me/current_channel/12?comment=22 @other_channel"

	got, pending, err := svc.rewritePostLinks(t.Context(), mapping, text)

	if err != nil || pending || got != want {
		t.Fatalf("got %q pending=%t err=%v, want %q", got, pending, err, want)
	}
}
