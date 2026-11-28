package service

import (
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestVKUploadMediaType(t *testing.T) {
	jpeg := []byte{0xff, 0xd8, 0xff}
	png := []byte("\x89PNG\r\n\x1a\n")
	for _, data := range [][]byte{jpeg, png} {
		if got := vkUploadMediaType(domain.MediaTypeDocument, data); got != domain.MediaTypePhoto {
			t.Errorf("для изображения в документе получен тип %q", got)
		}
	}
	if got := vkUploadMediaType(domain.MediaTypeDocument, []byte("%PDF-1.7")); got != domain.MediaTypeDocument {
		t.Errorf("для PDF получен тип %q", got)
	}
	if got := vkUploadMediaType(domain.MediaTypeDocument, []byte("RIFF\x00\x00\x00\x00WEBPVP8 ")); got != "webp" {
		t.Errorf("для WebP получен тип %q", got)
	}
}

func TestCommentPollText(t *testing.T) {
	poll := &telegram.Poll{Question: "Чай?", Options: []string{"Да", "Нет"}}
	want := "Подпись\n\nОпрос: Чай?\n1. Да\n2. Нет"
	if got := commentPollText("Подпись", poll); got != want {
		t.Errorf("текст опроса = %q, ожидалось %q", got, want)
	}
}

func TestFormatCommentText(t *testing.T) {
	for _, tc := range []struct {
		author telegram.CommentAuthor
		text   string
		want   string
	}{
		{telegram.CommentAuthor{Name: "Иван Петров", Username: "ivan"}, "Привет", "Иван Петров (@ivan): «Привет»"},
		{telegram.CommentAuthor{Name: "Иван Петров", Username: "ivan"}, "", "Иван Петров (@ivan)"},
		{telegram.CommentAuthor{Name: "Иван Петров"}, "Привет", "Иван Петров: «Привет»"},
		{telegram.CommentAuthor{}, "От имени группы", "От имени группы"},
	} {
		if got := formatCommentText(tc.author, tc.text); got != tc.want {
			t.Errorf("текст комментария = %q, ожидалось %q", got, tc.want)
		}
	}
}

func TestTelegramCommentParents(t *testing.T) {
	comments := []telegram.Comment{
		{Message: telegram.Message{MessageID: 7}, ReplyToID: 2},
		{Message: telegram.Message{MessageID: 8}, ReplyToID: 7},
		{Message: telegram.Message{MessageID: 9}, ReplyToID: 8},
		{Message: telegram.Message{MessageID: 11}, ReplyToID: 10},
	}
	parents := telegramCommentParents(comments)
	if len(parents) != 2 || parents[8] != 7 || parents[9] != 8 {
		t.Fatalf("неверные связи между комментариями: %v", parents)
	}
}

func TestOrderCommentsByParentKeepsSourceOrderWherePossible(t *testing.T) {
	comments := []*domain.Comment{
		{TelegramMessageID: 100},
		{TelegramMessageID: 2, TelegramReplyToID: 90},
		{TelegramMessageID: 7},
		{TelegramMessageID: 90},
	}
	got, err := orderCommentsByParent(comments)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []int{100, 90, 2, 7} {
		if got[i].TelegramMessageID != id {
			t.Fatalf("comment %d = %d, want %d", i, got[i].TelegramMessageID, id)
		}
	}
}

func TestGroupMessages(t *testing.T) {
	msgs := []telegram.Message{
		{MessageID: 1},
		{MessageID: 2, GroupedID: 100},
		{MessageID: 3, GroupedID: 100},
		{MessageID: 4, GroupedID: 100},
		{MessageID: 5},
		{MessageID: 6, GroupedID: 200},
		{MessageID: 7, GroupedID: 300},
	}

	groups := groupMessages(msgs)
	wantSizes := []int{1, 3, 1, 1, 1}
	if len(groups) != len(wantSizes) {
		t.Fatalf("ожидалось %d групп, получено %d", len(wantSizes), len(groups))
	}
	for i, size := range wantSizes {
		if len(groups[i]) != size {
			t.Errorf("группа %d: ожидалось %d сообщений, получено %d", i, size, len(groups[i]))
		}
	}
	if groups[1][0].MessageID != 2 {
		t.Errorf("альбом должен начинаться с сообщения 2, получено %d", groups[1][0].MessageID)
	}
}
