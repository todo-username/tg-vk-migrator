package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type commentCall struct {
	reply             int64
	text, media, guid string
}

func commentWithVideos(first, count, parent int, group int64, author telegram.CommentAuthor, text string) []telegram.Comment {
	var replies []telegram.Comment
	for i := 0; i < count; i++ {
		replies = append(replies, telegram.Comment{
			Message:   telegram.Message{MessageID: first + i, GroupedID: group, Media: []telegram.Media{{Type: domain.MediaTypeVideo}}},
			ReplyToID: parent, Author: author,
		})
	}
	replies[0].Text = text
	return replies
}

func migrateFormattedComments(t *testing.T, replies []telegram.Comment) []commentCall {
	t.Helper()

	return migrateFormattedCommentsInMode(t, domain.CommentModeAll, replies)
}

func migrateFormattedCommentsInMode(t *testing.T, mode domain.CommentMode, replies []telegram.Comment) []commentCall {
	t.Helper()
	var rows []*domain.Comment
	var calls []commentCall
	all := func(context.Context, int64) ([]*domain.Comment, error) { return rows, nil }
	repo := &MockCommentRepository{
		CreateFunc: func(_ context.Context, c *domain.Comment) error {
			c.ID = int64(len(rows) + 1)
			if c.TelegramMediaThreadID != 0 {
				ids := c.TelegramAlbumIDs
				if len(ids) == 0 {
					ids = []int{c.TelegramMessageID}
				}
				var media []string
				for _, id := range ids {
					media = append(media, fmt.Sprintf("video-9_%d", id))
				}
				c.VKAttachment = strings.Join(media, ",")
			}
			rows = append(rows, c)
			return nil
		},
		GetPendingByPostIDFunc: all,
		GetAllByPostIDFunc:     all,
		FindCommentParentFunc: func(_ context.Context, _ int64, id int) (int64, bool, bool, error) {
			for _, row := range rows {
				if (row.TelegramMessageID == id || slices.Contains(row.TelegramAlbumIDs, id)) && row.Status == domain.StatusCompleted {
					return row.VKCommentIDs[len(row.VKCommentIDs)-1], true, true, nil
				}
			}
			t.Fatalf("parent %d was not published before child", id)
			return 0, false, false, nil
		},
		MarkCompletedFunc: func(_ context.Context, id, vkID int64, edit *domain.PostLinkEdit, ids []int64) error {
			row := rows[id-1]
			if !slices.Equal(row.VKCommentIDs, ids) || len(ids) == 0 || vkID != ids[0] || edit != nil {
				t.Fatalf("unexpected completion of %d: %v %v", id, ids, edit)
			}
			row.Status = domain.StatusCompleted
			return nil
		},
		SaveVKCommentIDsFunc: func(_ context.Context, id int64, ids []int64) error {
			rows[id-1].VKCommentIDs = slices.Clone(ids)
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	client := &MockVKClient{
		CreateCommentFunc: func(_ context.Context, groupID, postID, reply int64, text, guid string, media ...string) (int64, error) {
			if groupID != 9 || postID != 409 {
				t.Fatalf("wrong target %d/%d", groupID, postID)
			}
			calls = append(calls, commentCall{reply, text, strings.Join(media, ","), guid})
			return 500 + int64(len(calls)), nil
		},
	}
	svc := &MigrationService{commentRepo: repo, vkClient: client, tgClient: &MockTGClient{}, log: nopLogger{}, cfg: &config.Config{}}
	post := &domain.Post{ID: 14, TelegramChannelID: 123, VKGroupID: 9, CommentMode: mode}
	svc.tgClient = &MockTGClient{LinkedDiscussionIDFunc: func(context.Context, int64) (int64, error) {
		return 21, nil
	}}
	if err := svc.storeCommentReplies(t.Context(), post, []int{109}, 109, replies, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.migrateComments(t.Context(), post, 409, false, false); err != nil {
		t.Fatal(err)
	}
	return calls
}

func TestMigrateSplitOwnerReplyKeepsSameNativeParent(t *testing.T) {
	replies := []telegram.Comment{{Message: telegram.Message{MessageID: 10, Text: "parent"}, Author: telegram.CommentAuthor{Name: "Max"}}}
	replies = append(replies, commentWithVideos(11, 5, 10, 100, telegram.CommentAuthor{}, "reply")...)

	got := migrateFormattedComments(t, replies)

	want := []commentCall{
		{0, "Max\nparent", "", "4a81e89f2f94c612e5fc35cb_0"},
		{501, "→ Max\nreply", "video-9_11,video-9_12", "f28059e71e9adf54c145dbe3_0"},
		{501, "→ Max", "video-9_13,video-9_14", "f28059e71e9adf54c145dbe3_1"},
		{501, "→ Max", "video-9_15", "f28059e71e9adf54c145dbe3_2"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CreateComment calls = %+v, want %+v", got, want)
	}
}

func TestMigrateSplitTopLevelCommentKeepsAuthorOnEveryPart(t *testing.T) {
	replies := commentWithVideos(10, 5, 0, 100, telegram.CommentAuthor{Name: "Ivan", Username: "fixture_comment_user"}, "caption @fixture_comment_user https://t.me/other_channel/10")

	got := migrateFormattedComments(t, replies)

	want := []commentCall{
		{0, "Ivan (fixture_comment_user)\ncaption @fixture_comment_user @other_channel", "video-9_10,video-9_11", "4a81e89f2f94c612e5fc35cb_0"},
		{0, "Ivan (fixture_comment_user)", "video-9_12,video-9_13", "4a81e89f2f94c612e5fc35cb_1"},
		{0, "Ivan (fixture_comment_user)", "video-9_14", "4a81e89f2f94c612e5fc35cb_2"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CreateComment calls = %+v, want %+v", got, want)
	}
}

func TestMigrateMultilevelCommentThreadPreservesDirectAddressees(t *testing.T) {
	ivan := telegram.CommentAuthor{Name: "Ivan", Username: "fixture_comment_user"}
	alex := telegram.CommentAuthor{Name: "Alex", Username: "alex"}
	max := telegram.CommentAuthor{Name: "Max", Username: "max"}
	owner := telegram.CommentAuthor{}

	replies := commentWithVideos(10, 3, 0, 100, ivan, "")
	ownerReply := commentWithVideos(13, 2, 11, 101, owner, "")
	ownerReply[0].ChannelTitle = "Учебный канал"
	ownerReply[1].ChannelTitle = "Учебный канал"
	replies = append(replies, ownerReply...)
	replies = append(replies, commentWithVideos(15, 2, 14, 102, alex, "for owner")...)
	replies = append(replies, commentWithVideos(17, 3, 16, 103, max, "for Alex")...)
	replies = append(replies,
		telegram.Comment{Message: telegram.Message{MessageID: 20, Text: "from Ivan"}, ReplyToID: 17, Author: ivan},
		telegram.Comment{Message: telegram.Message{MessageID: 21, Text: "from owner"}, ReplyToID: 18},
		telegram.Comment{Message: telegram.Message{MessageID: 22, Text: "independent"}},
	)

	got := migrateFormattedComments(t, replies)

	want := []commentCall{
		{0, "Ivan (fixture_comment_user)", "video-9_10,video-9_11", "4a81e89f2f94c612e5fc35cb_0"},
		{0, "Ivan (fixture_comment_user)", "video-9_12", "4a81e89f2f94c612e5fc35cb_1"},
		{502, "→ Ivan (fixture_comment_user)", "video-9_13,video-9_14", "f28059e71e9adf54c145dbe3_0"},
		{503, "Alex (alex) → Учебный канал\nfor owner", "video-9_15,video-9_16", "2234b57992abd4f1985393b6_0"},
		{504, "Max (max) → Alex (alex)\nfor Alex", "video-9_17,video-9_18", "14bf59fa223a1edca932e479_0"},
		{504, "Max (max) → Alex (alex)", "video-9_19", "14bf59fa223a1edca932e479_1"},
		{506, "Ivan (fixture_comment_user) → Max (max)\nfrom Ivan", "", "f894226e85d408e213393956_0"},
		{506, "→ Max (max)\nfrom owner", "", "8cb6dabae9a46ef9391d6d7b_0"},
		{0, "independent", "", "3aad9a8337cd52ba2eab707a_0"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CreateComment calls = %+v, want %+v", got, want)
	}
}

func TestMigrateCommentReplyWithNoUsernames(t *testing.T) {
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 10, Text: "question"}, Author: telegram.CommentAuthor{Name: "Max"}},
		{Message: telegram.Message{MessageID: 11, Text: "answer"}, ReplyToID: 10, Author: telegram.CommentAuthor{Name: "Alex"}},
	}

	got := migrateFormattedComments(t, replies)

	want := []commentCall{{0, "Max\nquestion", "", "4a81e89f2f94c612e5fc35cb_0"}, {501, "Alex → Max\nanswer", "", "f28059e71e9adf54c145dbe3_0"}}
	if !slices.Equal(got, want) {
		t.Fatalf("CreateComment calls = %+v, want %+v", got, want)
	}
}

func TestMigrateReplyIdentifiesExactAlbumMember(t *testing.T) {
	replies := commentWithVideos(10, 3, 0, 100, telegram.CommentAuthor{Name: "First"}, "")
	// Имя участника определяем по ID сообщения: у него собственные данные профиля, хотя VK использует последний опубликованный ID альбома.
	replies[1].Author = telegram.CommentAuthor{Name: "Mentioned", Username: "mentioned"}
	replies = append(replies, telegram.Comment{Message: telegram.Message{MessageID: 13, Text: "answer"}, ReplyToID: 11})

	got := migrateFormattedComments(t, replies)

	want := []commentCall{
		{0, "First", "video-9_10,video-9_11", "4a81e89f2f94c612e5fc35cb_0"},
		{0, "First", "video-9_12", "4a81e89f2f94c612e5fc35cb_1"},
		{502, "→ Mentioned (mentioned)\nanswer", "", "f28059e71e9adf54c145dbe3_0"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CreateComment calls = %+v, want %+v", got, want)
	}
}

func TestVideoAlbumReplyKeepsNinePartsWithoutSyntheticText(t *testing.T) {
	author := telegram.CommentAuthor{Name: "Автор"}
	replies := commentWithVideos(157, 3, 0, 100, author, "")
	replies = append(replies, commentWithVideos(160, 5, 0, 200, author, "")...)
	replies = append(replies, commentWithVideos(165, 1, 0, 0, author, "")...)
	replies = append(replies, commentWithVideos(171, 5, 161, 300, author, "исходный ответ")...)
	for i := range replies {
		replies[i].DiscussionID = 8
	}
	wantMedia := []string{
		"video-9_157,video-9_158", "video-9_159",
		"video-9_160,video-9_161", "video-9_162,video-9_163", "video-9_164",
		"video-9_165", "video-9_171,video-9_172", "video-9_173,video-9_174", "video-9_175",
	}
	wantReply := []int64{0, 0, 0, 0, 0, 0, 505, 505, 505}
	wantText := []string{"Автор", "Автор", "Автор", "Автор", "Автор", "Автор",
		"Автор → Автор\nисходный ответ", "Автор → Автор", "Автор → Автор"}

	calls := migrateFormattedComments(t, replies)

	if len(calls) != len(wantMedia) {
		t.Fatalf("части комментариев: %v", calls)
	}
	for i, call := range calls {
		if call.media != wantMedia[i] || call.reply != wantReply[i] || call.text != wantText[i] {
			t.Errorf("часть %d: %+v", i+1, call)
		}
	}
}

func TestDiscussionCommentModeRepliesOnlyOnFirstPart(t *testing.T) {
	replies := commentWithVideos(10, 2, 0, 50, telegram.CommentAuthor{}, "родитель")
	replies = append(replies, telegram.Comment{
		Message: telegram.Message{MessageID: 12, Text: "личный текст"}, ReplyToID: 11,
		Author: telegram.CommentAuthor{Name: "Личный автор", Username: "private"},
	})
	replies = append(replies, commentWithVideos(13, 5, 12, 100, telegram.CommentAuthor{}, "ответ @private")...)
	for i := range replies {
		replies[i].DiscussionID = 21
		switch {
		case replies[i].MessageID < 12:
			replies[i].SenderChannelID = 21
		case replies[i].MessageID > 12:
			replies[i].SenderChannelID = 123
		}
	}

	got := migrateFormattedCommentsInMode(t, domain.CommentModeDiscussion, replies)

	var parents []int64
	for _, part := range got {
		parents = append(parents, part.reply)
		if strings.Contains(part.text, "Личный автор") || strings.Contains(part.text, "личный текст") {
			t.Fatalf("раскрыты данные исключённого родителя: %+v", part)
		}
	}
	if !slices.Equal(parents, []int64{0, 501, 0, 0}) {
		t.Fatalf("связи ответа по частям: %v", parents)
	}
	if !strings.Contains(got[1].text, "ответ @private") {
		t.Fatalf("изменён текст допущенного ответа: %+v", got[1])
	}
}

func TestDiscussionAndAllCommentHeadersUseSourceAndChatNames(t *testing.T) {
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 1, Text: "First"}, DiscussionID: 21, SenderChannelID: 123,
			Author: telegram.CommentAuthor{Name: "Test Channel"}},
		{Message: telegram.Message{MessageID: 2, Text: "Reply"}, DiscussionID: 21, SenderChannelID: 21,
			ReplyToID: 1, Author: telegram.CommentAuthor{Name: "Test Group чат"}},
		{Message: telegram.Message{MessageID: 3, Text: "Private"}, DiscussionID: 21, ReplyToID: 2,
			Author: telegram.CommentAuthor{Name: "Test User", Username: "example_user"}},
		{Message: telegram.Message{MessageID: 4, Text: "Last"}, DiscussionID: 21, SenderChannelID: 123,
			ReplyToID: 3, Author: telegram.CommentAuthor{Name: "Test Channel"}},
	}
	for _, tc := range []struct {
		mode domain.CommentMode
		want []string
	}{
		{domain.CommentModeDiscussion, []string{"Test Channel\nFirst", "Test Group чат → Test Channel\nReply", "Test Channel → Test Group чат\nLast"}},
		{domain.CommentModeAll, []string{"Test Channel\nFirst", "Test Group чат → Test Channel\nReply",
			"Test User (example_user) → Test Group чат\nPrivate", "Test Channel → Test User (example_user)\nLast"}},
		{domain.CommentModeNone, nil},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			calls := migrateFormattedCommentsInMode(t, tc.mode, replies)

			var text []string
			for _, call := range calls {
				text = append(text, call.text)
			}
			if !slices.Equal(text, tc.want) {
				t.Fatalf("подписи %q, ожидались %q", text, tc.want)
			}
		})
	}
}
