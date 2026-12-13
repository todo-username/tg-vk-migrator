package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestAlbumReplyLinkIsDeferredUntilVKTargetIsAvailable(t *testing.T) {
	openDB := openIsolatedAuditDB(t)
	db := openDB()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	pair := domain.ChannelMapping{TelegramChannelID: -1000000000123, VKGroupID: 900000001}
	posts := repository.NewPostRepository(db)
	post := &domain.Post{TelegramChannelID: pair.TelegramChannelID, VKGroupID: pair.VKGroupID,
		TelegramMessageID: 1, GroupedID: 10, VKPostID: 201, Status: domain.StatusCompleted, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, []*domain.Media{{TelegramFileID: "123:601", TelegramMessageID: 601,
		TelegramFileType: domain.MediaTypePhoto, Status: domain.StatusCompleted}}); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 201); err != nil {
		t.Fatal(err)
	}
	post, err := posts.GetByTelegramMessage(ctx, pair.TelegramChannelID, pair.VKGroupID, 1)
	if err != nil {
		t.Fatal(err)
	}

	const telegramLink = "https://t.me/fixture_channel1/601?single"
	const vkLink = "https://vk.ru/wall-900000001_201"
	const label = "Ответ на элемент №10 альбома публикации: "
	const initial = "Исходная " + vkLink + "\n\n" + label + telegramLink
	const updated = "Исходная " + vkLink + "\n\n" + label + vkLink
	comments := repository.NewCommentRepository(db)
	if err := comments.Create(ctx, &domain.Comment{PostID: post.ID, TelegramMessageID: 602,
		Text: "Исходная https://t.me/c/123/1?single", ReplyContext: label + telegramLink,
		Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}

	available := false
	current := ""
	edits := 0
	client := &MockVKClient{
		CheckWallPostFunc: func(_ context.Context, groupID, postID int64) error {
			if groupID != pair.VKGroupID || postID != 201 {
				t.Fatalf("checked wrong VK target: %d/%d", groupID, postID)
			}
			if !available {
				return errors.New("wall post is temporarily unavailable")
			}
			return nil
		},
		CreateCommentFunc: func(_ context.Context, groupID, postID, parentID int64, text, _ string, attachments ...string) (int64, error) {
			if groupID != pair.VKGroupID || postID != 201 || parentID != 0 || text != initial || current != "" || len(attachments) != 0 {
				t.Fatalf("unexpected publication: %d/%d reply=%d text=%q attachments=%v", groupID, postID, parentID, text, attachments)
			}
			current = text
			return 202, nil
		},
		EditCommentFunc: func(_ context.Context, groupID, id int64, text string, attachments ...string) error {
			if groupID != pair.VKGroupID || id != 202 || text != updated || current != initial || len(attachments) != 0 {
				t.Fatalf("unexpected edit: %d/%d text=%q attachments=%v", groupID, id, text, attachments)
			}
			edits++
			current = text
			return nil
		},
	}
	tg := &MockTGClient{ChannelHasUsernameFunc: func(id int64, username string) bool {
		return id == pair.TelegramChannelID && username == "fixture_channel1"
	}}
	cfg := &config.Config{ChannelMappings: map[int64]int64{pair.TelegramChannelID: pair.VKGroupID}}
	svc := &MigrationService{tgClient: tg, vkClient: client, postRepo: posts, commentRepo: comments, cfg: cfg, log: nopLogger{}}
	if err := svc.migrateComments(ctx, post, post.VKPostID, true, false); err != nil {
		t.Fatal(err)
	}
	pending, err := posts.PendingLinkEdits(ctx, pair)
	if err != nil || len(pending) != 1 || pending[0].ReplyContext != label+telegramLink || pending[0].SentText != initial {
		t.Fatalf("unexpected queued edit: %+v error=%v", pending, err)
	}

	available = true
	reopened := openDB()
	restarted := &MigrationService{tgClient: &MockTGClient{}, vkClient: client, postRepo: repository.NewPostRepository(reopened),
		commentRepo: repository.NewCommentRepository(reopened), cfg: cfg, log: nopLogger{}}
	for range 2 {
		if err := restarted.SyncPostLinks(ctx, pair); err != nil {
			t.Fatal(err)
		}
	}
	if current != updated || edits != 1 {
		t.Fatalf("text=%q edits=%d", current, edits)
	}

	manual := LinkRepairRequest{ChannelID: pair.TelegramChannelID, GroupID: pair.VKGroupID,
		PostID: 201, CommentID: 202, TelegramURL: telegramLink, ChannelUsername: "fixture_channel1", ExpectedText: initial}
	repair := &testLinkRepairVK{MockVKClient: client}
	if got, state, wouldChange, err := RepairPublishedLink(ctx, restarted.postRepo, repository.NewCommentRepository(reopened), repair, pair, manual, false); err != nil ||
		got != updated || state != "fixture" || !wouldChange || repair.calls != 1 {
		t.Fatalf("dry-run: text=%q state=%q change=%t calls=%d err=%v", got, state, wouldChange, repair.calls, err)
	}
	manual.CommentID = 203
	if _, _, _, err := RepairPublishedLink(ctx, restarted.postRepo, repository.NewCommentRepository(reopened), repair, pair, manual, false); err == nil ||
		repair.calls != 1 {
		t.Fatalf("repair accepted an unknown VK comment: %v", err)
	}
}

type testLinkRepairVK struct {
	*MockVKClient
	calls int
}

func (v *testLinkRepairVK) RepairPublishedText(_ context.Context, _, _, _ int64, _, _, _ string, _, apply bool) (string, bool, error) {
	v.calls++
	if apply {
		return "", false, errors.New("dry-run tried to edit VK")
	}
	return "fixture", true, nil
}

func TestAnimationRepairQueuesUnresolvedAlbumReplyLink(t *testing.T) {
	db := openIsolatedAuditDB(t)()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	pair := domain.ChannelMapping{TelegramChannelID: 123, VKGroupID: 9}
	posts := repository.NewPostRepository(db)
	post := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: 1, VKPostID: 201,
		Status: domain.StatusCompleted, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 201); err != nil {
		t.Fatal(err)
	}
	const replyContext = "Ответ на элемент №10 альбома публикации: https://t.me/fixture_channel1/601?single"
	comment := &domain.Comment{ID: 1, TelegramMessageID: 10, VKAttachment: "video-9_7",
		VKCommentID: 202, VKCommentIDs: []int64{202}, ReplyContext: replyContext}
	repo := &MockCommentRepository{
		CommentMediaUploadFunc: func(context.Context, int64, string) (string, error) { return "video-9_70", nil },
	}
	edits := 0
	client := &MockVKClient{EditCommentFunc: func(_ context.Context, groupID, id int64, text string, attachments ...string) error {
		if groupID != 9 || id != 202 || text != replyContext || strings.Join(attachments, ",") != "video-9_70" {
			t.Fatalf("unexpected animation repair: %d/%d %q %v", groupID, id, text, attachments)
		}
		edits++
		return nil
	}}
	svc := buildRepairService(client, repo, comment, &MockTGClient{})
	svc.postRepo = posts
	replies := []telegram.Comment{{Message: telegram.Message{MessageID: 10, Media: []telegram.Media{{Type: domain.MediaTypeAnimation}}}}}
	if err := svc.repairCommentAnimations(ctx, post, 10, replies); err != nil {
		t.Fatal(err)
	}
	pending, err := posts.PendingLinkEdits(ctx, pair)
	if err != nil || edits != 1 || len(pending) != 1 || pending[0].VKCommentID != 202 || pending[0].SentText != replyContext ||
		pending[0].ReplyContext != replyContext || strings.Join(pending[0].Attachments, ",") != "video-9_70" {
		t.Fatalf("unexpected repair queue: %+v edits=%d error=%v", pending, edits, err)
	}
}

func TestPrivateTelegramLinkOnlyContentSkipsEmptyPublications(t *testing.T) {
	db := openIsolatedAuditDB(t)()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	posts, comments := repository.NewPostRepository(db), repository.NewCommentRepository(db)
	const source = "https://t.me/c/123/45"
	var postCalls, commentCalls int
	client := &MockVKClient{
		CreatePostFunc: func(_ context.Context, groupID int64, text string, attachments []string, _ string, _ bool) (int64, error) {
			postCalls++
			if groupID != 9 || text != "" || len(attachments) != 1 || attachments[0] != "photo-9_12" {
				t.Fatalf("пост %d, текст %q, вложения %v", groupID, text, attachments)
			}

			return 25, nil
		},
		CreateCommentFunc: func(_ context.Context, _, _ int64, parent int64, text, _ string, attachments ...string) (int64, error) {
			commentCalls++
			if parent != 0 || text != "Test User" || len(attachments) != 1 || attachments[0] != "photo-9_13" {
				t.Fatalf("родитель %d, текст %q, вложения %v", parent, text, attachments)
			}

			return 26, nil
		},
	}
	svc := &MigrationService{tgClient: &MockTGClient{}, vkClient: client, postRepo: posts, commentRepo: comments,
		mediaRepo: repository.NewMediaRepository(db), cfg: &config.Config{}, log: nopLogger{}}

	for _, withMedia := range []bool{false, true} {
		post := &domain.Post{TelegramChannelID: 7, VKGroupID: 9, TelegramMessageID: 1, Text: source,
			PreviewURL: source, Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
		var media []*domain.Media
		if withMedia {
			post.TelegramMessageID = 2
			post.MediaCount = 1
			media = []*domain.Media{{TelegramFileID: "7:2", TelegramMessageID: 2, TelegramFileType: domain.MediaTypePhoto,
				Status: domain.StatusCompleted}}
		}
		if err := posts.CreateWithMedia(ctx, post, media); err != nil {
			t.Fatal(err)
		}

		if withMedia {
			if _, err := db.ExecContext(ctx, `UPDATE media SET vk_attachment_type = 'photo', vk_attachment_id = '-9_12'
				WHERE post_id = $1`, post.ID); err != nil {
				t.Fatal(err)
			}
		}

		if err := svc.migratePost(ctx, post); err != nil {
			t.Fatal(err)
		}

		saved, err := posts.GetByTelegramMessage(ctx, 7, 9, post.TelegramMessageID)
		if err != nil || saved.Text != source {
			t.Fatalf("исходный пост %+v, ошибка %v", saved, err)
		}
		if !withMedia {
			if saved.Status != domain.StatusSkipped || saved.VKPostID != 0 || postCalls != 0 {
				t.Fatalf("пустой пост %+v, публикаций %d", saved, postCalls)
			}

			continue
		}

		if saved.VKPostID != 25 || postCalls != 1 {
			t.Fatalf("пост с вложением %+v, публикаций %d", saved, postCalls)
		}
		for id := 31; id <= 32; id++ {
			comment := &domain.Comment{PostID: saved.ID, TelegramMessageID: id, Text: source,
				TelegramHeader: "Test User", Status: domain.StatusPending, CreatedAt: time.Unix(int64(id), 0)}
			if id == 32 {
				comment.TelegramReplyToID = 31
				comment.TelegramMediaThreadID = 2
			}
			if err := comments.Create(ctx, comment); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.ExecContext(ctx, `UPDATE comments SET vk_attachment = 'photo-9_13'
			WHERE post_id = $1 AND telegram_message_id = 32`, saved.ID); err != nil {
			t.Fatal(err)
		}
		saved.CommentMode = domain.CommentModeAll

		for range 2 {
			if err := svc.migrateComments(ctx, saved, saved.VKPostID, false, false); err != nil {
				t.Fatal(err)
			}
		}

		rows, err := comments.GetAllByPostID(ctx, saved.ID)
		if err != nil || len(rows) != 2 || rows[0].Status != domain.StatusCompleted || rows[0].VKCommentID != 0 ||
			rows[0].Text != source || commentCalls != 1 || rows[1].VKCommentID != 26 {
			t.Fatalf("комментарии %+v, вызовов %d, ошибка %v", rows, commentCalls, err)
		}
	}

	const pendingURL = "https://t.me/c/7/88"
	mapping := domain.ChannelMapping{TelegramChannelID: 7, VKGroupID: 9}
	original := "Test (" + pendingURL + ") (https://t.me/c/123/45)"

	text, pending, err := svc.rewritePublicationText(ctx, mapping, original, "")

	if err != nil || !pending || text != "Test ("+pendingURL+")" {
		t.Fatalf("ожидающая ссылка %q, pending=%t, ошибка %v", text, pending, err)
	}

	target := &domain.Post{TelegramChannelID: 7, VKGroupID: 9, TelegramMessageID: 88,
		Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, target, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, target.ID, 27); err != nil {
		t.Fatal(err)
	}
	restarted := &MigrationService{tgClient: &MockTGClient{}, postRepo: repository.NewPostRepository(db), cfg: &config.Config{}}

	text, pending, err = restarted.rewritePublicationText(ctx, mapping, original, "")

	if err != nil || pending || text != "Test (https://vk.ru/wall-9_27)" {
		t.Fatalf("разрешённая ссылка %q, pending=%t, ошибка %v", text, pending, err)
	}

}
