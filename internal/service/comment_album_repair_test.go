package service

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestRepairAlbumOnlyEditsAffectedPartAndKeepsCaption(t *testing.T) {
	stored := &domain.Comment{ID: 1, TelegramMessageID: 10, TelegramAlbumIDs: []int{10, 11, 12, 13, 14},
		VKCommentID: 40, VKCommentIDs: []int64{40, 41, 42}, Text: "album caption",
		VKAttachment: "photo-9_7,photo-9_8,video-9_9,photo-9_11,video-9_12"}
	var edits []int64
	uploads := 0
	vk := &MockVKClient{
		UploadDocumentFunc: func(context.Context, int64, []byte, string) (string, string, error) {
			uploads++
			return "doc", fmt.Sprintf("-9_%d", 9+uploads), nil
		},
		EditCommentFunc: func(_ context.Context, _ int64, id int64, text string, attachments ...string) error {
			edits = append(edits, id)
			want := map[int64][]string{41: {"doc-9_10", "photo-9_11"}, 42: {"doc-9_11"}}
			if text != "" || !slices.Equal(attachments, want[id]) {
				return fmt.Errorf("unexpected edit %d %q %v", id, text, attachments)
			}
			return nil
		},
	}
	repo := &MockCommentRepository{}
	svc := buildRepairService(vk, repo, stored, &MockTGClient{
		DownloadCommentMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
			return &telegram.DownloadedFile{Data: []byte("GIF89a"), MimeType: "image/gif", Type: domain.MediaTypeAnimation, FileName: "test.gif"}, nil
		},
	})
	repo.SaveAttachmentFunc = func(_ context.Context, _ int64, attachment string) error {
		stored.VKAttachment = attachment
		return nil
	}
	replies := []telegram.Comment{
		{Message: telegram.Message{MessageID: 10, Media: []telegram.Media{{Type: domain.MediaTypePhoto}}}},
		{Message: telegram.Message{MessageID: 11, Media: []telegram.Media{{Type: domain.MediaTypePhoto}}}},
		{Message: telegram.Message{MessageID: 12, Text: "member caption", Media: []telegram.Media{{Type: domain.MediaTypeAnimation}}}},
		{Message: telegram.Message{MessageID: 13, Media: []telegram.Media{{Type: domain.MediaTypePhoto}}}},
		{Message: telegram.Message{MessageID: 14, Media: []telegram.Media{{Type: domain.MediaTypeAnimation}}}},
	}

	err := svc.repairCommentAnimations(t.Context(), &domain.Post{ID: 1, VKGroupID: 9, VKPostID: 75}, 2, replies)

	if err != nil || uploads != 2 || !slices.Equal(edits, []int64{41, 42}) || stored.VKAttachment != "photo-9_7,photo-9_8,doc-9_10,photo-9_11,doc-9_11" {
		t.Fatalf("repair=%v uploads=%d edits=%v attachments=%q", err, uploads, edits, stored.VKAttachment)
	}
}
