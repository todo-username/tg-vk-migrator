package service

import "testing"

func TestReplaceTelegramPostLinks(t *testing.T) {
	input := "🎬 [сюда] (https://t.me/s/todo_gv/81?single), t.me/c/4108964294/80! _https://telegram.me/todo_gv/81_ " +
		"tg://privatepost?channel=4108964294&post=81 https://unrelated.test/t.me/todo_gv/81 faket.me/todo_gv/81"
	want := "🎬 [сюда] (https://vk.ru/wall-123_901), t.me/c/4108964294/80! _(https://vk.ru/wall-123_901)_ " +
		"https://vk.ru/wall-123_901 https://unrelated.test/t.me/todo_gv/81 faket.me/todo_gv/81"
	got, unresolved, err := replaceTelegramPostLinks(input, func(ref telegramPostLink) (string, bool, error) {
		if ref.username != "todo_gv" && ref.channelID != 4108964294 {
			t.Errorf("unexpected post reference: %+v", ref)
		}
		if ref.messageID == 80 {
			return "", true, nil
		}
		if ref.messageID != 81 {
			t.Errorf("unexpected message ID: %d", ref.messageID)
		}
		return "https://vk.ru/wall-123_901", false, nil
	})
	if err != nil || !unresolved || got != want {
		t.Fatalf("text = %q, unresolved = %t, err = %v, want %q and pending link", got, unresolved, err, want)
	}
}
