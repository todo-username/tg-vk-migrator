package service

import (
	"context"
	"slices"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestRepairRoundVideoAppendsOnlyMissingPart(t *testing.T) {
	for _, tc := range []struct {
		name, savedPlan string
		wantEdits       []int64
		wantText        []string
		wantPlanSaves   int
	}{
		{"восстановление по позиции", "", []int64{40}, []string{"Alex → Max\ncaption"}, 1},
		{"возобновление сохранённого плана", "photo-9_7,video-9_8,photo-9_9", []int64{40, 41}, []string{"Alex → Max\ncaption", "Alex → Max"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comment := &domain.Comment{ID: 1, TelegramMessageID: 10, Text: "caption", TelegramHeader: "Alex → Max", TelegramReplyToID: 9,
				VKCommentID: 40, VKCommentIDs: []int64{40}, VKAttachment: "photo-9_7,video-9_8,photo-9_9", VKRepairAttachment: tc.savedPlan}
			planSaves := 0
			repo := &MockCommentRepository{
				FindCommentParentFunc: func(_ context.Context, postID int64, messageID int) (int64, bool, bool, error) {
					if postID != 2 || messageID != 9 {
						t.Fatalf("unexpected parent lookup: %d/%d", postID, messageID)
					}
					return 39, true, true, nil
				},
				GetPublishedCommentWithAttachmentFunc: func(context.Context, int64, int, string) (*domain.Comment, error) {
					return comment, nil
				},
				GetAllByPostIDFunc: func(context.Context, int64) ([]*domain.Comment, error) {
					return []*domain.Comment{comment}, nil
				},
				SaveRepairAttachmentFunc: func(_ context.Context, _ int64, attachments string) error {
					planSaves++
					comment.VKRepairAttachment = attachments
					return nil
				},
				SaveVKCommentIDsFunc: func(_ context.Context, _ int64, ids []int64) error {
					comment.VKCommentIDs = slices.Clone(ids)
					return nil
				},
				SaveRoundVideoRepairFunc: func(_ context.Context, _ *domain.Comment, attached, text, _ string) error {
					if text != "Alex → Max\ncaption" {
						t.Fatalf("queued edit text = %q", text)
					}
					comment.VKAttachment = attached
					comment.VKRepairAttachment = ""
					return nil
				},
			}
			creates := 0
			var edits []int64
			var editTexts []string
			svc := &MigrationService{log: nopLogger{}, cfg: &config.Config{}, vkClient: &MockVKClient{
				CreateCommentFunc: func(_ context.Context, groupID, postID, reply int64, text, guid string, attachments ...string) (int64, error) {
					creates++
					if groupID != 9 || postID != 42 || reply != 39 || text != "Alex → Max" || guid != "33911c30b6abb57d46851f8a_1" || !slices.Equal(attachments, []string{"photo-9_9"}) {
						t.Fatalf("unexpected missing part: %d/%d reply=%d text=%q guid=%q attachments=%v", groupID, postID, reply, text, guid, attachments)
					}
					return 41, nil
				},
				EditCommentFunc: func(_ context.Context, _, vkID int64, text string, _ ...string) error {
					edits = append(edits, vkID)
					editTexts = append(editTexts, text)
					if !slices.Equal(comment.VKCommentIDs, []int64{40, 41}) {
						t.Fatalf("editing before saving IDs: %v", comment.VKCommentIDs)
					}
					return nil
				},
			}}
			post := &domain.Post{ID: 2, VKGroupID: 9, VKPostID: 42}
			replies := []telegram.Comment{{Message: telegram.Message{MessageID: 10, Media: []telegram.Media{
				{Type: domain.MediaTypePhoto, Index: 0},
				{Type: domain.MediaTypeVideo, Index: 1},
				{Type: domain.MediaTypePhoto, Index: 2},
			}}}}
			repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
				return repo, func() {}, nil
			}
			svc.commentRepo = repo

			err := svc.repairCommentAnimations(t.Context(), post, 10, replies)

			if err != nil || creates != 1 || !slices.Equal(edits, tc.wantEdits) || comment.VKRepairAttachment != "" || !slices.Equal(editTexts, tc.wantText) || planSaves != tc.wantPlanSaves {
				t.Fatalf("repair = %v, creates=%d, edits=%v %q, repair state=%q, plan saves=%d", err, creates, edits, editTexts, comment.VKRepairAttachment, planSaves)
			}
		})
	}
}
