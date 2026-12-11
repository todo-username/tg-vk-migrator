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
	pair := domain.ChannelMapping{TelegramChannelID: -1000000000123, VKGroupID: 236346904}
	posts := repository.NewPostRepository(db)
	post := &domain.Post{TelegramChannelID: pair.TelegramChannelID, VKGroupID: pair.VKGroupID,
		TelegramMessageID: 1, GroupedID: 10, VKPostID: 279, Status: domain.StatusCompleted, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, []*domain.Media{{TelegramFileID: "123:757", TelegramMessageID: 757,
		TelegramFileType: domain.MediaTypePhoto, Status: domain.StatusCompleted}}); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 279); err != nil {
		t.Fatal(err)
	}
	post, err := posts.GetByTelegramMessage(ctx, pair.TelegramChannelID, pair.VKGroupID, 1)
	if err != nil {
		t.Fatal(err)
	}

	const telegramLink = "https://t.me/todo_channelname/757?single"
	const vkLink = "https://vk.ru/wall-236346904_279"
	const label = "Ответ на элемент №10 альбома публикации: "
	const initial = "Исходная " + vkLink + "\n\n" + label + telegramLink
	const updated = "Исходная " + vkLink + "\n\n" + label + vkLink
	comments := repository.NewCommentRepository(db)
	if err := comments.Create(ctx, &domain.Comment{PostID: post.ID, TelegramMessageID: 758,
		Text: "Исходная https://t.me/c/123/1?single", ReplyContext: label + telegramLink,
		Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}

	available := false
	current := ""
	edits := 0
	client := &MockVKClient{
		CheckWallPostFunc: func(_ context.Context, groupID, postID int64) error {
			if groupID != pair.VKGroupID || postID != 279 {
				t.Fatalf("checked wrong VK target: %d/%d", groupID, postID)
			}
			if !available {
				return errors.New("wall post is temporarily unavailable")
			}
			return nil
		},
		CreateCommentFunc: func(_ context.Context, groupID, postID, parentID int64, text, _ string, attachments ...string) (int64, error) {
			if groupID != pair.VKGroupID || postID != 279 || parentID != 0 || text != initial || current != "" || len(attachments) != 0 {
				t.Fatalf("unexpected publication: %d/%d reply=%d text=%q attachments=%v", groupID, postID, parentID, text, attachments)
			}
			current = text
			return 280, nil
		},
		EditCommentFunc: func(_ context.Context, groupID, id int64, text string, attachments ...string) error {
			if groupID != pair.VKGroupID || id != 280 || text != updated || current != initial || len(attachments) != 0 {
				t.Fatalf("unexpected edit: %d/%d text=%q attachments=%v", groupID, id, text, attachments)
			}
			edits++
			current = text
			return nil
		},
	}
	tg := &MockTGClient{ChannelHasUsernameFunc: func(id int64, username string) bool {
		return id == pair.TelegramChannelID && username == "todo_channelname"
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
		PostID: 279, CommentID: 280, TelegramURL: telegramLink, ChannelUsername: "todo_channelname", ExpectedText: initial}
	repair := &testLinkRepairVK{MockVKClient: client}
	if got, state, wouldChange, err := RepairPublishedLink(ctx, restarted.postRepo, repository.NewCommentRepository(reopened), repair, pair, manual, false); err != nil ||
		got != updated || state != "fixture" || !wouldChange || repair.calls != 1 {
		t.Fatalf("dry-run: text=%q state=%q change=%t calls=%d err=%v", got, state, wouldChange, repair.calls, err)
	}
	manual.CommentID = 281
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
	post := &domain.Post{TelegramChannelID: 123, VKGroupID: 9, TelegramMessageID: 1, VKPostID: 279,
		Status: domain.StatusCompleted, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 279); err != nil {
		t.Fatal(err)
	}
	const replyContext = "Ответ на элемент №10 альбома публикации: https://t.me/todo_channelname/757?single"
	comment := &domain.Comment{ID: 1, TelegramMessageID: 10, VKAttachment: "video-9_7",
		VKCommentID: 280, VKCommentIDs: []int64{280}, ReplyContext: replyContext}
	repo := &MockCommentRepository{
		CommentMediaUploadFunc: func(context.Context, int64, string) (string, error) { return "video-9_70", nil },
	}
	edits := 0
	client := &MockVKClient{EditCommentFunc: func(_ context.Context, groupID, id int64, text string, attachments ...string) error {
		if groupID != 9 || id != 280 || text != replyContext || strings.Join(attachments, ",") != "video-9_70" {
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
	if err != nil || edits != 1 || len(pending) != 1 || pending[0].VKCommentID != 280 || pending[0].SentText != replyContext ||
		pending[0].ReplyContext != replyContext || strings.Join(pending[0].Attachments, ",") != "video-9_70" {
		t.Fatalf("unexpected repair queue: %+v edits=%d error=%v", pending, edits, err)
	}
}
