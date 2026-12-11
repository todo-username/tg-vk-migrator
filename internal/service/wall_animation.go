package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func isTelegramAnimation(mediaType string) bool {
	return mediaType == domain.MediaTypeAnimation || mediaType == domain.MediaTypeTGS
}

func (s *MigrationService) downloadPostMedia(ctx context.Context, media *domain.Media, download func(context.Context, int, int, int64) (*telegram.DownloadedFile, error)) (*telegram.DownloadedFile, error) {
	file, err := download(ctx, media.TelegramMessageID, media.TelegramMediaIndex, s.cfg.MaxFileSizeBytes())
	if err != nil {
		// Если повторное скачивание исходника не удалось, сохранённый GIF всё ещё можно использовать.
		if media.Status != domain.StatusCompleted {
			s.mediaRepo.UpdateStatus(ctx, media.ID, domain.StatusFailed, err.Error())
		}

		return nil, fmt.Errorf("download media %d (message %d): %w", media.ID, media.TelegramMessageID, err)
	}

	return file, nil
}

func (s *MigrationService) savePostMedia(ctx context.Context, post *domain.Post, media *domain.Media, file *telegram.DownloadedFile) (string, string, error) {
	return s.recordMediaUpload(ctx, post.VKGroupID, file,
		func(ctx context.Context) error {
			return s.mediaRepo.BeginMediaUpload(ctx, media.ID, media.VKAttachmentType, media.VKAttachmentID)
		},
		func(ctx context.Context) error { return s.mediaRepo.CancelMediaUpload(ctx, media.ID) },
		func(ctx context.Context, video string) error {
			return s.mediaRepo.SaveMediaVideoReservation(ctx, media.ID, video)
		},
		func(ctx context.Context, kind, id string) error {
			return s.mediaRepo.MarkUploaded(ctx, media.ID, kind, id)
		})
}

func (s *MigrationService) uploadWallAnimation(ctx context.Context, post *domain.Post, media *domain.Media, source *telegram.DownloadedFile) (string, error) {
	gif := *source
	var err error
	switch {
	case source.Type == domain.MediaTypeTGS:
		gif.Data, err = tgsAsGIF(ctx, source.Data)
	case http.DetectContentType(source.Data) != "image/gif":
		gif.Data, err = wallAnimationAsGIF(ctx, source.Data, source.MimeType == "video/webm")
	}

	if err != nil {
		return "", fmt.Errorf("convert Telegram animation to GIF: %w", err)
	}

	gif.Type = domain.MediaTypeDocument
	gif.FileName = mediaFileName(source.FileName, ".gif")

	kind, id, err := s.recordUpload(ctx, func(start func() error) (string, string, error) {
		if err := start(); err != nil {
			return "", "", err
		}

		return s.vkClient.UploadWallGIF(ctx, post.VKGroupID, gif.Data, gif.FileName)
	}, func(ctx context.Context) error {
		return s.mediaRepo.BeginMediaUpload(ctx, media.ID, media.VKAttachmentType, media.VKAttachmentID)
	}, func(ctx context.Context) error {
		return s.mediaRepo.CancelMediaUpload(ctx, media.ID)
	}, func(ctx context.Context, kind, id string) error {
		return s.mediaRepo.MarkUploaded(ctx, media.ID, kind, id)
	})
	if err == nil {
		s.log.Info("GIF document uploaded", "media_id", media.ID, "source_type", source.Type, "format", "gif")

		return kind + id, nil
	}

	var rejection *vk.GIFRejection
	if ctx.Err() != nil || errors.Is(err, repository.ErrVKUploadPending) || !errors.As(err, &rejection) {
		return "", err
	}

	data := source.Data
	if source.Type == domain.MediaTypeTGS {
		data = gif.Data
	}

	attachment, fallbackErr := s.uploadAnimationMP4(ctx, post, media, source, data, rejection)
	if fallbackErr != nil {
		return "", errors.Join(err, fallbackErr)
	}

	return attachment, nil
}

func (s *MigrationService) uploadAnimationMP4(ctx context.Context, post *domain.Post, media *domain.Media, source *telegram.DownloadedFile, data []byte, rejection *vk.GIFRejection) (string, error) {
	s.log.Info("VK rejected GIF, trying MP4", "media_id", media.ID, "source_type", source.Type,
		"format", "mp4", "stage", rejection.Stage, "error", rejection)

	if http.DetectContentType(data) != "video/mp4" {
		var err error
		data, err = animationAsMP4(ctx, data)
		if err != nil {
			return "", fmt.Errorf("convert animation %d to MP4: %w", media.ID, err)
		}
	}

	video := *source
	video.Type, video.FileName, video.Data = domain.MediaTypeVideo, mediaFileName(source.FileName, ".mp4"), data
	kind, id, err := s.savePostMedia(ctx, post, media, &video)
	if err != nil {
		return "", fmt.Errorf("upload MP4 fallback for animation %d: %w", media.ID, err)
	}

	return kind + id, nil
}

func (s *MigrationService) replaceRejectedWallGIF(ctx context.Context, post *domain.Post, attachments []string, rejection *vk.GIFRejection) (bool, error) {
	mediaList, err := s.mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil {
		return false, err
	}

	var selected *domain.Media
	var index int
	for _, media := range mediaList {
		if media.VKAttachmentType != "doc" || !isTelegramAnimation(media.TelegramFileType) {
			continue
		}

		attachment := media.VKAttachmentType + media.VKAttachmentID
		parts := strings.SplitN(attachment, "_", 3)
		identity := strings.Join(parts[:min(2, len(parts))], "_")
		if rejection.Attachment != "" && rejection.Attachment != identity {
			continue
		}

		i := slices.Index(attachments, attachment)
		if i < 0 {
			continue
		}

		if selected != nil {
			return false, fmt.Errorf("VK did not identify which GIF attachment of post %d was rejected", post.ID)
		}

		selected, index = media, i
	}

	if selected == nil {
		return false, nil
	}

	if selected.VKUploadPending {
		return false, fmt.Errorf("media %d has an %w", selected.ID, repository.ErrVKUploadPending)
	}

	download := s.tgClient.PostMediaDownloader(post.TelegramChannelID, []int{selected.TelegramMessageID})
	file, err := s.downloadPostMedia(ctx, selected, download)
	if err != nil {
		return false, err
	}

	if !isTelegramAnimation(file.Type) {
		return false, fmt.Errorf("media %d is no longer a Telegram animation", selected.ID)
	}

	data := file.Data
	if file.Type == domain.MediaTypeTGS {
		data, err = tgsAsGIF(ctx, file.Data)
		if err != nil {
			return false, err
		}
	}

	var replacement string
	if err := s.retryOperation(ctx, func() error {
		var err error
		replacement, err = s.uploadAnimationMP4(ctx, post, selected, file, data, rejection)

		return err
	}); err != nil {
		return false, err
	}
	attachments[index] = replacement

	return true, nil
}

// refreshSavedGIFKeys восстанавливает ключи старых квитанций после явного отказа стены.
// При проверке одного вложения документ сверяется даже при наличии ключа.
func (s *MigrationService) refreshSavedGIFKeys(ctx context.Context, post *domain.Post, attachments []string, checkKeyed bool) (updated, confirmed bool, err error) {
	mediaList, err := s.mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil {
		return false, false, err
	}

	for _, media := range mediaList {
		id := media.VKAttachmentID
		if media.Status != domain.StatusCompleted || media.VKUploadPending || media.VKAttachmentType != "doc" ||
			!isTelegramAnimation(media.TelegramFileType) {
			continue
		}

		parts := strings.SplitN(id, "_", 3)
		if len(parts) < 2 || len(parts) == 3 && !checkKeyed {
			continue
		}

		i := slices.Index(attachments, "doc"+id)
		if i < 0 {
			continue
		}

		bareID := strings.Join(parts[:2], "_")

		key, err := s.vkClient.DocumentAccessKey(ctx, bareID)
		if err != nil {
			return false, false, err
		}

		// Если VK не вернул ключ для ранее сохранённой квитанции с ключом, отправленный ключ подтвердить нельзя.
		confirmed = len(attachments) == 1 && (id == bareID || key != "")
		keyedID := bareID + "_" + key
		changed := key != "" && keyedID != id
		if changed {
			if err := s.mediaRepo.SaveDocumentAccessKey(ctx, media.ID, id, keyedID); err != nil {
				return false, false, fmt.Errorf("save VK document key for media %d: %w", media.ID, err)
			}
			attachments[i] = "doc" + keyedID
			updated = true
		}
		s.log.Info("Checked saved wall GIF key", "post_id", post.ID, "media_id", media.ID,
			"document_id", bareID, "had_access_key", id != bareID, "has_access_key", key != "", "key_updated", changed)
	}

	return updated, confirmed, nil
}
