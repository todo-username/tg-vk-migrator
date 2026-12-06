package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestMigrateCommentsProtectsChronologyWithLegacyID(t *testing.T) {
	current := &domain.Comment{ID: 1, TelegramMessageID: 10, Text: "earlier"}
	later := &domain.Comment{ID: 2, TelegramMessageID: 11, VKCommentID: 99, Status: domain.StatusFailed}
	creates, completions := 0, 0
	repo := &MockCommentRepository{
		GetPendingByPostIDFunc: func(context.Context, int64) ([]*domain.Comment, error) {
			return []*domain.Comment{current, later}, nil
		},
		GetAllByPostIDFunc: func(context.Context, int64) ([]*domain.Comment, error) {
			return []*domain.Comment{current, later}, nil
		},
		MarkCompletedFunc: func(context.Context, int64, int64, *domain.PostLinkEdit, []int64) error {
			completions++
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	svc := &MigrationService{
		commentRepo: repo,
		cfg:         &config.Config{},
		log:         nopLogger{},
		vkClient: &MockVKClient{
			CreateCommentFunc: func(context.Context, int64, int64, int64, string, string, ...string) (int64, error) {
				creates++
				return 100, nil
			},
		},
	}

	err := svc.migrateComments(t.Context(), &domain.Post{ID: 1}, 42, false, false)

	if err == nil || !strings.Contains(err.Error(), "chronology guard") || creates != 0 || completions != 0 {
		t.Fatalf("migration = %v, creates = %d, completions = %d", err, creates, completions)
	}
}

func TestMigrateCommentsStopsAfterLostIDAndRestart(t *testing.T) {
	current := &domain.Comment{ID: 1, TelegramMessageID: 10, Text: "caption", TelegramMediaThreadID: 3, VKAttachment: "photo-1_1,photo-1_2,photo-1_3"}
	creates, completions := 0, 0
	pending := false
	repo := &MockCommentRepository{
		BeginCommentPublicationFunc: func(context.Context, int64) error {
			if pending {
				return errors.New("unresolved VK publication")
			}
			pending = true
			return nil
		},
		GetPendingByPostIDFunc: func(context.Context, int64) ([]*domain.Comment, error) {
			return []*domain.Comment{current}, nil
		},
		GetAllByPostIDFunc: func(context.Context, int64) ([]*domain.Comment, error) {
			return []*domain.Comment{current}, nil
		},
		SaveVKCommentIDsFunc: func(context.Context, int64, []int64) error {
			return errors.New("database unavailable after VK success")
		},
		MarkCompletedFunc: func(context.Context, int64, int64, *domain.PostLinkEdit, []int64) error {
			completions++
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	client := &MockVKClient{
		CreateCommentFunc: func(context.Context, int64, int64, int64, string, string, ...string) (int64, error) {
			creates++
			return int64(100 + creates), nil
		},
	}
	for i := 0; i < 2; i++ {
		svc := &MigrationService{commentRepo: repo, cfg: &config.Config{RetryMaxAttempts: 2}, log: nopLogger{}, vkClient: client}
		if err := svc.migrateComments(t.Context(), &domain.Post{ID: 1}, 42, false, false); err == nil {
			t.Fatalf("run %d: expected incomplete migration", i+1)
		}
	}
	if creates != 1 || completions != 0 {
		t.Fatalf("creates = %d, completions = %d", creates, completions)
	}
}

func TestAnimationRepairReusesUploadedMediaAfterEditFailure(t *testing.T) {
	comment := &domain.Comment{ID: 1, TelegramMessageID: 10, Text: "caption", TelegramHeader: "Max → Alex", VKAttachment: "video-9_7,photo-9_8", VKCommentID: 40}
	editErr := errors.New("edit unavailable")
	uploads, edits := 0, 0
	client := &MockVKClient{
		UploadDocumentFunc: func(context.Context, int64, []byte, string) (string, string, error) {
			uploads++
			return "doc", "-9_1", nil
		},
		EditCommentFunc: func(_ context.Context, groupID, commentID int64, text string, attachments ...string) error {
			edits++
			if groupID != 9 || commentID != 40 || text != "Max → Alex\ncaption" || !slices.Equal(attachments, []string{"doc-9_1", "photo-9_8"}) {
				t.Fatalf("edit target=%d/%d, attachments=%v", groupID, commentID, attachments)
			}
			if edits == 1 {
				return editErr
			}
			return nil
		},
		CreateCommentFunc: func(context.Context, int64, int64, int64, string, string, ...string) (int64, error) {
			t.Fatal("repair created a new comment instead of editing")
			return 0, nil
		},
	}
	repo := &MockCommentRepository{
		SaveRepairAttachmentFunc: func(_ context.Context, _ int64, attachment string) error {
			comment.VKRepairAttachment = attachment
			return nil
		},
		SaveAttachmentFunc: func(_ context.Context, _ int64, attachment string) error {
			comment.VKAttachment = attachment
			comment.VKRepairAttachment = ""
			return nil
		},
	}
	svc := buildRepairService(client, repo, comment, &MockTGClient{
		DownloadCommentMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
			return &telegram.DownloadedFile{Data: []byte("GIF89a"), MimeType: "image/gif", Type: domain.MediaTypeAnimation, FileName: "test.gif"}, nil
		},
	})
	post := &domain.Post{ID: 2, VKGroupID: 9, VKPostID: 42}
	replies := []telegram.Comment{{Message: telegram.Message{
		MessageID: 10, Media: []telegram.Media{{Type: domain.MediaTypeAnimation}},
	}}}

	err := svc.repairCommentAnimations(t.Context(), post, 5, replies)
	if !errors.Is(err, editErr) || comment.VKAttachment != "video-9_7,photo-9_8" {
		t.Fatalf("first repair: attachment=%q, error=%v", comment.VKAttachment, err)
	}
	err = svc.repairCommentAnimations(t.Context(), post, 5, replies)

	if err != nil || comment.VKAttachment != "doc-9_1,photo-9_8" || uploads != 1 || edits != 2 {
		t.Fatalf("second repair: attachment=%q, uploads=%d, edits=%d, error=%v", comment.VKAttachment, uploads, edits, err)
	}
}

func TestMigrateCommentsRestoresExistingPartWhenVideoBecomesReady(t *testing.T) {
	comment := &domain.Comment{
		ID: 1, TelegramMessageID: 10, Text: "caption", TelegramMediaThreadID: 3,
		VKCommentIDs: []int64{40}, VKAttachment: "photo-9_7,video-9_8",
	}
	edits, completions := 0, 0
	repo := &MockCommentRepository{
		GetPendingByPostIDFunc: func(context.Context, int64) ([]*domain.Comment, error) {
			return []*domain.Comment{comment}, nil
		},
		MarkCompletedFunc: func(_ context.Context, id, vkID int64, edit *domain.PostLinkEdit, ids []int64) error {
			completions++
			if id != 1 || vkID != 40 || edit != nil || !slices.Equal(ids, []int64{40}) || edits != 1 {
				t.Fatalf("completed before restoring native video: id=%d, vkID=%d, edit=%v, ids=%v, edits=%d", id, vkID, edit, ids, edits)
			}
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	svc := &MigrationService{commentRepo: repo, cfg: &config.Config{}, log: nopLogger{}, vkClient: &MockVKClient{
		VerifyCommentFunc: func(context.Context, int64, int64, int64, ...string) error { return vk.ErrCommentAttachmentsMissing },
		EditCommentFunc: func(_ context.Context, groupID, vkID int64, text string, attachments ...string) error {
			edits++
			if groupID != 9 || vkID != 40 || text != "caption" || !slices.Equal(attachments, []string{"photo-9_7", "video-9_8"}) {
				t.Fatalf("restored wrong comment: %d/%d %q %v", groupID, vkID, text, attachments)
			}
			return nil
		},
		CreateCommentFunc: func(context.Context, int64, int64, int64, string, string, ...string) (int64, error) {
			t.Fatal("duplicate VK comment created")
			return 0, nil
		},
	}}

	err := svc.migrateComments(t.Context(), &domain.Post{ID: 2, VKGroupID: 9}, 42, false, false)

	if err != nil || edits != 1 || completions != 1 {
		t.Fatalf("migration = %v, edits=%d, completions=%d", err, edits, completions)
	}
}

func TestMigrateCommentsResumesPartsAndRepliesToLastParentPart(t *testing.T) {
	parent := &domain.Comment{ID: 1, TelegramMessageID: 10, Text: "parent", TelegramMediaThreadID: 3,
		VKAttachment: "photo-9_1,photo-9_2,photo-9_3"}
	child := &domain.Comment{ID: 2, TelegramMessageID: 15, Text: "child", TelegramReplyToID: 12}
	repo := &MockCommentRepository{
		GetPendingByPostIDFunc: func(context.Context, int64) ([]*domain.Comment, error) {
			return []*domain.Comment{parent, child}, nil
		},
		GetAllByPostIDFunc: func(context.Context, int64) ([]*domain.Comment, error) {
			return []*domain.Comment{parent, child}, nil
		},
		FindCommentParentFunc: func(_ context.Context, _ int64, sourceID int) (int64, bool, bool, error) {
			if sourceID != 12 || parent.Status != domain.StatusCompleted || !slices.Equal(parent.VKCommentIDs, []int64{90, 50}) {
				t.Fatalf("child checked before parent completed: source=%d, parent=%+v", sourceID, parent)
			}
			return 50, true, true, nil
		},
		SaveVKCommentIDsFunc: func(_ context.Context, id int64, ids []int64) error {
			if id == parent.ID {
				parent.VKCommentIDs = slices.Clone(ids)
			}
			return nil
		},
		MarkCompletedFunc: func(_ context.Context, id, vkID int64, _ *domain.PostLinkEdit, _ []int64) error {
			if id == parent.ID && vkID == 90 {
				parent.Status = domain.StatusCompleted
			} else if id == child.ID && vkID == 100 {
				child.Status = domain.StatusCompleted
			}
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}
	type publishedPart struct {
		reply int64
		text  string
		media []string
	}
	var calls []publishedPart
	client := &MockVKClient{
		CreateCommentFunc: func(_ context.Context, _, _ int64, reply int64, text, _ string, media ...string) (int64, error) {
			calls = append(calls, publishedPart{reply, text, slices.Clone(media)})
			switch len(calls) {
			case 1:
				return 90, nil
			case 2:
				return 0, api.ErrParam
			case 3:
				return 50, nil
			case 4:
				return 100, nil
			default:
				t.Fatal("duplicate publication")
				return 0, nil
			}
		},
	}
	svc := &MigrationService{commentRepo: repo, cfg: &config.Config{}, log: nopLogger{}, vkClient: client}
	post := &domain.Post{ID: 2, VKGroupID: 9}

	err := svc.migrateComments(t.Context(), post, 42, false, false)
	if !errors.Is(err, api.ErrParam) || parent.Status == domain.StatusCompleted || child.Status == domain.StatusCompleted ||
		!slices.Equal(parent.VKCommentIDs, []int64{90}) || len(calls) != 2 {
		t.Fatalf("partial run: error=%v, parent=%+v, child=%+v, calls=%v", err, parent, child, calls)
	}
	err = svc.migrateComments(t.Context(), post, 42, false, false)

	want := []publishedPart{
		{0, "parent", []string{"photo-9_1", "photo-9_2"}},
		{0, "", []string{"photo-9_3"}},
		{0, "", []string{"photo-9_3"}},
		{50, "child", nil},
	}
	if err != nil || parent.Status != domain.StatusCompleted || child.Status != domain.StatusCompleted ||
		!slices.EqualFunc(calls, want, func(a, b publishedPart) bool {
			return a.reply == b.reply && a.text == b.text && slices.Equal(a.media, b.media)
		}) {
		t.Fatalf("resumed run: error=%v, parent=%+v, child=%+v, calls=%v", err, parent, child, calls)
	}
}

func TestPublishPostRejectsOverflowBeforeMediaUpload(t *testing.T) {
	svc := &MigrationService{}
	post := &domain.Post{MediaCount: 10, Poll: &domain.Poll{Question: "poll"}}

	id, edit, err := svc.publishPost(t.Context(), post)

	if id != 0 || edit != nil || err == nil || !strings.Contains(err.Error(), "11 attachments") {
		t.Fatalf("publish = %d, %v, %v", id, edit, err)
	}
}

func TestMigrateVideoAlbumsPublishesReadyPrefixAndResumes(t *testing.T) {
	comments := []*domain.Comment{
		{ID: 1, TelegramMessageID: 157, TelegramMediaThreadID: 109, Text: "first", TelegramHeader: "Ivan (@ivan)", TelegramAlbumIDs: []int{157, 158, 159},
			VKAttachment: "video-9_1,video-9_2,video-9_3"},
		{ID: 2, TelegramMessageID: 160, TelegramMediaThreadID: 109, Text: "second", TelegramHeader: "→ Ivan (@ivan)", TelegramReplyToID: 159,
			VKAttachment: "video-9_4,video-9_5,video-9_6,video-9_7,video-9_8"},
		{ID: 3, TelegramMessageID: 165, TelegramMediaThreadID: 109, Text: "third", TelegramHeader: "Alex", VKAttachment: "video-9_9"},
		{ID: 4, TelegramMessageID: 166, TelegramMediaThreadID: 109, Text: "fourth", TelegramHeader: "Max",
			VKAttachment: "video-9_10,video-9_11,video-9_12,video-9_13,video-9_14"},
	}
	all := func(context.Context, int64) ([]*domain.Comment, error) {
		rows := make([]*domain.Comment, 0, len(comments))
		for _, comment := range comments {
			row := *comment
			row.VKCommentIDs = slices.Clone(comment.VKCommentIDs)
			rows = append(rows, &row)
		}
		return rows, nil
	}
	repo := &MockCommentRepository{
		GetPendingByPostIDFunc: all,
		GetAllByPostIDFunc:     all,
		FindCommentParentFunc: func(_ context.Context, _ int64, sourceID int) (int64, bool, bool, error) {
			parent := comments[0]
			if sourceID != 159 || parent.Status != domain.StatusCompleted || !slices.Equal(parent.VKCommentIDs, []int64{501, 502}) {
				t.Fatalf("reply resolved before the parent album finished: %+v", parent)
			}
			return 502, true, true, nil
		},
		SaveVKCommentIDsFunc: func(_ context.Context, id int64, ids []int64) error {
			comments[id-1].VKCommentIDs = slices.Clone(ids)
			return nil
		},
		MarkCompletedFunc: func(_ context.Context, id, vkID int64, edit *domain.PostLinkEdit, ids []int64) error {
			comment := comments[id-1]
			if edit != nil || len(ids) == 0 || vkID != ids[0] || !slices.Equal(comment.VKCommentIDs, ids) {
				t.Fatalf("unexpected completion: id=%d vkID=%d edit=%v ids=%v", id, vkID, edit, ids)
			}
			comment.Status = domain.StatusCompleted
			return nil
		},
		SaveAttachmentFunc: func(_ context.Context, id int64, attachments string) error {
			comments[id-1].VKAttachment = attachments
			return nil
		},
	}
	repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
		return repo, func() {}, nil
	}

	stalled := true
	var checks []string
	check := func(_ context.Context, attachments []string) ([]string, error) {
		checks = append(checks, strings.Join(attachments, ","))
		if stalled && slices.Contains(attachments, "video-9_6") {
			return attachments, vk.ErrCommentVideosProcessing
		}
		if slices.Equal(attachments, []string{"video-9_4", "video-9_5"}) {
			return []string{"video-9_4_fixture_key", "video-9_5"}, nil
		}
		return attachments, nil
	}
	var calls []commentCall
	client := &MockVKClient{
		PrepareCommentVideosFunc: check,
		CheckCommentVideosFunc: func(ctx context.Context, attachments, _ []string) ([]string, error) {
			return check(ctx, attachments)
		},
		CreateCommentFunc: func(_ context.Context, groupID, postID, reply int64, text, guid string, media ...string) (int64, error) {
			if groupID != 9 || postID != 409 {
				t.Fatalf("wrong target: group=%d post=%d", groupID, postID)
			}
			calls = append(calls, commentCall{reply, text, strings.Join(media, ","), guid})
			return int64(500 + len(calls)), nil
		},
		EditCommentFunc: func(context.Context, int64, int64, string, ...string) error {
			t.Fatal("already published part edited during resume")
			return nil
		},
		UploadVideoFunc: func(context.Context, int64, []byte, string) (string, string, error) {
			t.Fatal("saved video uploaded again")
			return "", "", nil
		},
	}
	newService := func() *MigrationService {
		return &MigrationService{commentRepo: repo, cfg: &config.Config{}, log: nopLogger{}, vkClient: client}
	}
	post := &domain.Post{ID: 14, VKGroupID: 9}
	want := []commentCall{
		{0, "Ivan (@ivan)\nfirst", "video-9_1,video-9_2", "4a81e89f2f94c612e5fc35cb_0"},
		{0, "Ivan (@ivan)", "video-9_3", "4a81e89f2f94c612e5fc35cb_1"},
		{502, "→ Ivan (@ivan)\nsecond", "video-9_4_fixture_key,video-9_5", "f28059e71e9adf54c145dbe3_0"},
		{502, "→ Ivan (@ivan)", "video-9_6,video-9_7", "f28059e71e9adf54c145dbe3_1"},
		{502, "→ Ivan (@ivan)", "video-9_8", "f28059e71e9adf54c145dbe3_2"},
		{0, "Alex\nthird", "video-9_9", "2234b57992abd4f1985393b6_0"},
		{0, "Max\nfourth", "video-9_10,video-9_11", "14bf59fa223a1edca932e479_0"},
		{0, "Max", "video-9_12,video-9_13", "14bf59fa223a1edca932e479_1"},
		{0, "Max", "video-9_14", "14bf59fa223a1edca932e479_2"},
	}

	err := newService().migrateComments(t.Context(), post, 409, false, false)
	if err == nil || !strings.Contains(err.Error(), "160 is waiting for videos in part 2 of 3") ||
		!slices.Equal(calls, want[:3]) || !slices.Equal(comments[1].VKCommentIDs, []int64{503}) ||
		comments[1].Status == domain.StatusCompleted || !strings.HasPrefix(comments[1].VKAttachment, "video-9_4_fixture_key,") {
		t.Fatalf("first run: err=%v publications=%v second group=%+v", err, calls, comments[1])
	}
	stalled = false
	err = newService().migrateComments(t.Context(), post, 409, false, false)

	if err != nil || !slices.Equal(calls, want) {
		t.Fatalf("resumed run: err=%v publications=%v", err, calls)
	}
	wantChecks := []string{
		"video-9_1,video-9_2", "video-9_3", "video-9_4,video-9_5", "video-9_6,video-9_7",
		"video-9_6,video-9_7", "video-9_8", "video-9_9", "video-9_10,video-9_11", "video-9_12,video-9_13", "video-9_14",
	}
	if !slices.Equal(checks, wantChecks) {
		t.Fatalf("readiness checks = %v", checks)
	}
	for i, comment := range comments {
		if comment.Status != domain.StatusCompleted || len(comment.VKCommentIDs) != []int{2, 3, 1, 3}[i] {
			t.Fatalf("group %d incomplete: %+v", i+1, comment)
		}
	}
}
