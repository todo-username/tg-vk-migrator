package service

import "testing"

func TestReplaceTelegramPostLinks(t *testing.T) {
	input := "🎬 [сюда] (https://t.me/s/fixture_channel/91?single), t.me/c/4201234501/90! _https://telegram.me/fixture_channel/91_ " +
		"tg://privatepost?channel=4201234501&post=91 https://unrelated.test/t.me/fixture_channel/91 faket.me/fixture_channel/91"
	want := "🎬 [сюда] (https://vk.ru/wall-123_901), t.me/c/4201234501/90! _(https://vk.ru/wall-123_901)_ " +
		"https://vk.ru/wall-123_901 https://unrelated.test/t.me/fixture_channel/91 faket.me/fixture_channel/91"

	got, unresolved, err := replaceTelegramPostLinks(input, func(ref telegramPostLink) (string, bool, error) {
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
