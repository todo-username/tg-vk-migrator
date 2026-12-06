package service

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestCommentAlbumsKeepOrderAndReplyAliases(t *testing.T) {
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 80, Text: "parent"}},
		{Message: telegram.Message{MessageID: 83, GroupedID: 200, Media: []telegram.Media{{Type: "video"}}}, ReplyToID: 82},
		{Message: telegram.Message{MessageID: 81, GroupedID: 200, Media: []telegram.Media{{Type: "photo"}}}, ReplyToID: 80},
		{Message: telegram.Message{MessageID: 85, Text: "reply to last album item"}, ReplyToID: 83},
		{Message: telegram.Message{MessageID: 82, GroupedID: 200, Media: []telegram.Media{{Type: "photo"}}}},
		{Message: telegram.Message{MessageID: 86, Text: "nested reply"}, ReplyToID: 85},
	}
	albums := groupCommentAlbums(replies)
	if len(albums) != 4 || albums[1].canonicalID != 81 || !slices.Equal(albums[1].IDs(), []int{81, 82, 83}) {
		t.Fatalf("unexpected grouping: %+v", albums)
	}
	if albums[1].items[0].Media[0].Type != "photo" || albums[1].items[2].Media[0].Type != "video" {
		t.Fatal("mixed media not in Telegram order")
	}
	parents := albumCommentParents(albums, telegramCommentParents(replies))
	for child, want := range map[int]int{81: 80, 85: 81, 86: 85} {
		if got := parents[child].canonicalID; got != want {
			t.Errorf("parent of %d = %d, want %d", child, got, want)
		}
	}
}

func TestCommentReplyUsesPublishedAlbumCanonicalID(t *testing.T) {
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 82, GroupedID: 200, Media: []telegram.Media{{Type: "photo"}}}},
		{Message: telegram.Message{MessageID: 86, Text: "reply"}, ReplyToID: 82},
	}
	albums := groupCommentAlbums(replies)
	albums[0].canonicalID = 81
	if got := albumCommentParents(albums, telegramCommentParents(replies))[86].canonicalID; got != 81 {
		t.Fatalf("parent of 86 = %d, want stored album 81", got)
	}
}

func TestCommentAlbumFromPost4921(t *testing.T) {
	// Metadata read from the Telegram discussion of @todo_channelname/4921.
	var replies []telegram.Comment
	for id := 5582; id <= 5588; id++ {
		replies = append(replies, telegram.Comment{
			Message:   telegram.Message{MessageID: id, GroupedID: 14265714048577466, Media: []telegram.Media{{Type: "photo"}}},
			ReplyToID: 5572, // discussion's automatic post copy
		})
	}
	albums := groupCommentAlbums(replies)
	if len(albums) != 1 || !slices.Equal(albums[0].IDs(), []int{5582, 5583, 5584, 5585, 5586, 5587, 5588}) {
		t.Fatalf("expected the seven original photos in one comment: %+v", albums)
	}
	if got := albumCommentParents(albums, telegramCommentParents(replies))[5582].canonicalID; got != 0 {
		t.Fatalf("album should be a top-level VK comment, got parent %d", got)
	}
}

func TestForcedCommentBackfillPreservesStoredProgress(t *testing.T) {
	var stored []*domain.Comment
	repo := &MockCommentRepository{
		DBFunc: func() *sql.DB {
			t.Fatal("forced backfill took the path that deletes pending comment rows")
			return nil
		},
		CreateFunc: func(_ context.Context, comment *domain.Comment) error {
			stored = append(stored, comment)
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	svc := &MigrationService{commentRepo: repo}
	replies := []telegram.Comment{{Message: telegram.Message{MessageID: 8, Text: "caption"}}}

	err := svc.storeCommentAlbums(t.Context(), 5, 6, replies, nil, true)

	if err != nil || len(stored) != 1 || stored[0].PostID != 5 || stored[0].TelegramMessageID != 8 {
		t.Fatalf("stored comments = %v, error = %v", stored, err)
	}
}

func TestCommentAlbumElementContextPreservesCanonicalParent(t *testing.T) {
	// Arrange
	var stored []*domain.Comment
	repo := &MockCommentRepository{
		CreateFunc: func(_ context.Context, comment *domain.Comment) error {
			stored = append(stored, comment)
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	svc := &MigrationService{tgClient: &MockTGClient{}, commentRepo: repo}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 81, GroupedID: 200, Text: "подпись", Media: []telegram.Media{{Type: "photo", Spoiler: true}}}, DiscussionID: 42},
		{Message: telegram.Message{MessageID: 82, GroupedID: 200, Media: []telegram.Media{{Type: "video", Spoiler: true}}}, DiscussionID: 42},
		{Message: telegram.Message{MessageID: 83, GroupedID: 200, Media: []telegram.Media{{Type: "photo"}}}, DiscussionID: 42},
		{Message: telegram.Message{MessageID: 84, Text: "к фото"}, ReplyToID: 82, DiscussionID: 42},
		{Message: telegram.Message{MessageID: 85, Text: "к комментарию"}, ReplyToID: 84, DiscussionID: 42},
	}

	// Act
	err := svc.storeCommentAlbums(t.Context(), 5, 6, replies, nil, false)

	// Assert
	if err != nil || len(stored) != 3 {
		t.Fatalf("stored = %v, err = %v", stored, err)
	}
	if got := stored[0]; got.Text != "Внимание: вложение содержит спойлер.\n\nподпись" ||
		!slices.Equal(got.TelegramAlbumIDs, []int{81, 82, 83}) {
		t.Fatalf("spoiler album = %+v", got)
	}
	if got := stored[1]; got.TelegramReplyToID != 81 || got.Text != "к фото" ||
		got.ReplyContext != "Ответ на элемент №2 альбома комментария: https://t.me/c/42/82?single" {
		t.Fatalf("album reply = %+v", got)
	}
	if got := stored[2]; got.TelegramReplyToID != 84 || got.ReplyContext != "" {
		t.Fatalf("ordinary reply = %+v", got)
	}
}
