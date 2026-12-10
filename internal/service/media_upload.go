package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

var errMediaUploadIDNotSaved = errors.New("VK upload ID not saved")

// recordMediaUpload сохраняет намерение до первого вызова VK, а полученный ID — до следующей
// загрузки или публикации.
func (s *MigrationService) recordMediaUpload(ctx context.Context, groupID int64, file *telegram.DownloadedFile,
	begin, cancelUpload func(context.Context) error, reserveVideo func(context.Context, string) error,
	save func(context.Context, string, string) error,
) (string, string, error) {
	ctx = s.withVideoReservation(ctx, reserveVideo)

	return s.recordUpload(ctx, func(start func() error) (string, string, error) {
		return s.uploadMediaWithStart(ctx, groupID, file, start, s.vkClient.UploadPhoto)
	}, begin, cancelUpload, save)
}

func (s *MigrationService) withVideoReservation(ctx context.Context, save func(context.Context, string) error) context.Context {
	return vk.WithVideoUploadReservation(ctx, func(video string) error {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		return s.retryOperation(saveCtx, func() error { return save(saveCtx, video) })
	})
}

func (s *MigrationService) recordUpload(ctx context.Context, upload func(func() error) (string, string, error),
	begin, cancelUpload func(context.Context) error, save func(context.Context, string, string) error,
) (string, string, error) {
	started := false
	kind, id, err := upload(func() error {
		if started {
			return nil
		}

		if err := reserveVKOperation(ctx, begin, cancelUpload); err != nil {
			return err
		}
		started = true

		return nil
	})

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err != nil {
		if started {
			if uploadRejected(err) {
				if releaseErr := cancelUpload(saveCtx); releaseErr != nil {
					err = errors.Join(err, releaseErr, repository.ErrVKUploadPending)
				}
			} else {
				err = errors.Join(err, repository.ErrVKUploadPending)
			}
		}

		return "", "", err
	}

	if err := s.retryOperation(saveCtx, func() error { return save(saveCtx, kind, id) }); err != nil {
		safeID := id
		if kind == domain.MediaTypeVideo || kind == "doc" || kind == domain.MediaTypePhoto {
			parts := strings.SplitN(id, "_", 3)
			safeID = strings.Join(parts[:min(len(parts), 2)], "_")
		}

		return "", "", fmt.Errorf("%w for attachment %s%s: %w", errMediaUploadIDNotSaved, kind, safeID, err)
	}

	return kind, id, nil
}

func uploadRejected(err error) bool {
	var gifRejected *vk.GIFRejection

	return errors.As(err, &gifRejected) || errors.Is(err, vk.ErrUploadBeforeSave) || vk.PublicationRejected(err) || errors.Is(err, vk.ErrDocumentUploadDenied) || vk.IsDocumentFormatRejected(err)
}

// При сбое передачи может помочь новый URL. Явные отказы VK по правам или параметрам требуют
// действий за пределами цикла повторов.
func permanentMediaError(err error) bool {
	return errors.Is(err, errInvalidPhoto) || errors.Is(err, api.ErrParam) || errors.Is(err, api.ErrAuth) ||
		errors.Is(err, api.ErrAccess) || errors.Is(err, api.ErrPermission) ||
		errors.Is(err, vk.ErrDocumentTooLarge) || errors.Is(err, vk.ErrDocumentUploadDenied) || vk.IsDocumentFormatRejected(err)
}

// commentMediaAttachment переиспользует сохранённое вложение VK после сбоя сборки или сохранения
// всего альбома.
func (s *MigrationService) commentMediaAttachment(ctx context.Context, repo commentRepository, groupID, commentID int64, slot string, prepare func() (*telegram.DownloadedFile, error)) (string, error) {
	attachment, err := repo.CommentMediaUpload(ctx, commentID, slot)
	if err != nil || attachment != "" {
		return attachment, err
	}

	file, err := prepare()
	if err != nil {
		return "", err
	}

	ctx = s.withVideoReservation(ctx, func(ctx context.Context, video string) error {
		if file.RoundVideo {
			return repo.SaveCommentRoundVideoReservation(ctx, commentID, slot, video)
		}

		return repo.SaveCommentVideoReservation(ctx, commentID, slot, video)
	})

	var receipt domain.CommentPhotoReceipt
	kind, id, err := s.recordUpload(ctx, func(start func() error) (string, string, error) {
		return s.uploadMediaWithStart(ctx, groupID, file, start, func(ctx context.Context, groupID int64, data []byte, name string) (string, string, error) {
			kind, id, evidence, err := s.vkClient.UploadCommentPhoto(ctx, groupID, data, name)
			receipt = evidence

			return kind, id, err
		})
	},
		func(ctx context.Context) error { return repo.BeginCommentMediaUpload(ctx, commentID, slot) },
		func(ctx context.Context) error { return repo.CancelCommentMediaUpload(ctx, commentID, slot) },
		func(ctx context.Context, kind, id string) error {
			if kind == domain.MediaTypePhoto {
				return repo.SaveCommentPhotoUpload(ctx, commentID, slot, kind+id, receipt)
			}

			return repo.SaveCommentMediaUpload(ctx, commentID, slot, kind+id)
		})

	return kind + id, err
}

func commentPhotoContext(ctx context.Context, repo commentRepository, commentID int64, attachments []string) (context.Context, error) {
	if commentID == 0 || !slices.ContainsFunc(attachments, func(attachment string) bool {
		return strings.HasPrefix(attachment, "photo")
	}) {
		return ctx, nil
	}

	receipts, err := repo.CommentPhotoReceipts(ctx, commentID)
	if err != nil {
		return ctx, fmt.Errorf("load photo receipts for comment %d: %w", commentID, err)
	}

	return vk.WithCommentPhotoReceipts(ctx, receipts), nil
}

// reserveVKOperation снимает резервирование, если отмена обнаружена до передачи операции клиенту
// VK.
func reserveVKOperation(ctx context.Context, begin, release func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := begin(ctx); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		return errors.Join(err, release(saveCtx))
	}

	return nil
}
