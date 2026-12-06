package service

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestUploadRoutesDocumentMP4UsingMIMEAndSignature(t *testing.T) {
	// Arrange
	mp4 := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00mp42isom")
	m4a := []byte("\x00\x00\x00\x18ftypM4A \x00\x00\x00\x00M4A isom")
	for _, tt := range []struct {
		name, mime string
		payload    []byte
		want       string
	}{
		{"confirmed MP4", "video/mp4", mp4, "video"},
		{"MP4 suffix only", "application/octet-stream", []byte("%PDF-1.7"), "doc"},
		{"different MIME", "audio/mp4", m4a, "doc"},
		{"mismatched signature", "video/mp4", []byte("%PDF-1.7"), "doc"},
		{"audio container", "video/mp4", m4a, "doc"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			upload := func(kind string) func(context.Context, int64, []byte, string) (string, string, error) {
				return func(_ context.Context, group int64, data []byte, name string) (string, string, error) {
					calls++
					if group != 9 || name != "20261120_213456.mp4" || !slices.Equal(data, tt.payload) {
						t.Fatal("upload changed source bytes, name or target")
					}
					return kind, "-9_42", nil
				}
			}
			s := &MigrationService{vkClient: &MockVKClient{UploadVideoFunc: upload("video"), UploadDocumentFunc: upload("doc")}}
			file := &telegram.DownloadedFile{Type: domain.MediaTypeDocument, MimeType: tt.mime, FileName: "20261120_213456.mp4", Data: tt.payload}

			// Act
			kind, id, err := s.uploadMedia(t.Context(), 9, file)

			// Assert
			if err != nil || kind != tt.want || id != "-9_42" || calls != 1 {
				t.Fatalf("upload = %q/%q, calls=%d, error=%v", kind, id, calls, err)
			}
		})
	}
}

func TestStoredDocumentMP4ResumesWithVideoReceipt(t *testing.T) {
	// Arrange
	payload := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00mp42isom")
	state := &postMediaState{media: domain.Media{ID: 99, TelegramMessageID: 163, TelegramFileType: domain.MediaTypeDocument}}
	downloads, uploads := 0, 0
	tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
		downloads++
		return &telegram.DownloadedFile{Type: domain.MediaTypeDocument, MimeType: "video/mp4", Data: payload}, nil
	}}
	client := &MockVKClient{
		UploadVideoFunc: func(context.Context, int64, []byte, string) (string, string, error) {
			uploads++
			return "video", "-9_42_key", nil
		},
		UploadDocumentFunc: func(context.Context, int64, []byte, string) (string, string, error) {
			t.Fatal("sent confirmed MP4 at document endpoint")
			return "", "", nil
		},
	}
	post := &domain.Post{ID: 45, VKGroupID: 9, MediaCount: 1}
	makeService := func() *MigrationService {
		return &MigrationService{mediaRepo: state, tgClient: tg, vkClient: client, cfg: &config.Config{}, log: nopLogger{}}
	}

	// Act
	first, _, firstErr := makeService().processMedia(t.Context(), post)
	resumed, _, resumedErr := makeService().processMedia(t.Context(), post)

	// Assert
	if firstErr != nil || resumedErr != nil || downloads != 1 || uploads != 1 ||
		!slices.Equal(first, []string{"video-9_42_key"}) || !slices.Equal(resumed, first) ||
		state.media.TelegramFileType != domain.MediaTypeDocument || state.pending {
		t.Fatalf("first=%v/%v resumed=%v/%v downloads=%d uploads=%d media=%+v", first, firstErr, resumed, resumedErr, downloads, uploads, state.media)
	}
}

func TestCommentDocumentMP4UsesVideoAttachment(t *testing.T) {
	// Arrange
	payload := []byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00mp42isom")
	tg := retryCommentDownloader{&MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
		return &telegram.DownloadedFile{Type: domain.MediaTypeDocument, MimeType: "video/mp4", Data: payload}, nil
	}}}
	state := &commentMediaState{receipts: make(map[string]string)}
	svc := &MigrationService{tgClient: tg, vkClient: &MockVKClient{UploadVideoFunc: func(context.Context, int64, []byte, string) (string, string, error) {
		return "video", "-9_42_key", nil
	}}, cfg: &config.Config{}, log: nopLogger{}}
	comment := &domain.Comment{ID: 1, TelegramMessageID: 163, TelegramMediaThreadID: 3}

	// Act
	attachments, err := svc.commentAttachments(t.Context(), state, &domain.Post{VKGroupID: 9}, comment)

	// Assert
	if err != nil || !slices.Equal(attachments, []string{"video-9_42_key"}) || state.receipts["163:0"] != "video-9_42_key" {
		t.Fatalf("attachments=%v receipts=%v error=%v", attachments, state.receipts, err)
	}
}

func (s *postMediaState) CancelMediaUpload(context.Context, int64) error {
	s.pending = false
	return nil
}

func (s *postMediaState) UpdateStatus(_ context.Context, _ int64, status, _ string) error {
	s.media.Status = status
	return nil
}

func TestConfirmedDocumentSizeRejectionDoesNotDownloadOrUploadAgain(t *testing.T) {
	// Arrange
	state := &postMediaState{media: domain.Media{ID: 99, TelegramMessageID: 163, TelegramFileType: domain.MediaTypeDocument}}
	downloads, uploads := 0, 0
	tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
		downloads++
		return &telegram.DownloadedFile{Type: domain.MediaTypeDocument, MimeType: "application/pdf", Data: []byte("%PDF")}, nil
	}}
	client := &MockVKClient{UploadDocumentFunc: func(context.Context, int64, []byte, string) (string, string, error) {
		uploads++
		return "", "", errors.Join(vk.ErrUploadBeforeSave, vk.ErrDocumentTooLarge)
	}}
	post := &domain.Post{ID: 45, VKGroupID: 9, MediaCount: 1}
	makeService := func() *MigrationService {
		return &MigrationService{mediaRepo: state, tgClient: tg, vkClient: client, cfg: &config.Config{RetryMaxAttempts: 5}, log: nopLogger{}}
	}

	// Act
	_, _, firstErr := makeService().processMedia(t.Context(), post)
	_, _, resumedErr := makeService().processMedia(t.Context(), post)

	// Assert
	if !errors.Is(firstErr, vk.ErrDocumentTooLarge) || !errors.Is(resumedErr, vk.ErrDocumentTooLarge) ||
		errors.Is(firstErr, repository.ErrVKUploadPending) || downloads != 1 || uploads != 1 ||
		state.pending || state.media.Status != domain.StatusUploadTooLarge {
		t.Fatalf("first=%v resume=%v downloads=%d uploads=%d pending=%v media=%+v", firstErr, resumedErr, downloads, uploads, state.pending, state.media)
	}
}
