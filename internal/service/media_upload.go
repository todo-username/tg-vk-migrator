package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

var errMediaUploadIDNotSaved = errors.New("VK upload ID not saved")

// recordMediaUpload persists the intent before the first VK call and saves the
// returned ID before another upload or publication can start.
func (s *MigrationService) recordMediaUpload(ctx context.Context, groupID int64, file *telegram.DownloadedFile,
	begin, cancelUpload func(context.Context) error, save func(context.Context, string, string) error,
) (string, string, error) {
	return s.recordUpload(ctx, func(start func() error) (string, string, error) {
		return s.uploadMediaWithStart(ctx, groupID, file, start)
	}, begin, cancelUpload, save)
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
		if kind == domain.MediaTypeVideo || kind == "doc" {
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

// commentMediaAttachment reuses the saved VK attachment even if composing or
// storing the complete album failed in a prior run.
func (s *MigrationService) commentMediaAttachment(ctx context.Context, repo commentRepository, groupID, commentID int64, slot string, file *telegram.DownloadedFile) (string, error) {
	attachment, err := repo.CommentMediaUpload(ctx, commentID, slot)
	if err != nil || attachment != "" {
		return attachment, err
	}
	kind, id, err := s.recordMediaUpload(ctx, groupID, file,
		func(ctx context.Context) error { return repo.BeginCommentMediaUpload(ctx, commentID, slot) },
		func(ctx context.Context) error { return repo.CancelCommentMediaUpload(ctx, commentID, slot) },
		func(ctx context.Context, kind, id string) error {
			return repo.SaveCommentMediaUpload(ctx, commentID, slot, kind+id)
		})
	return kind + id, err
}

// reserveVKOperation releases a reservation when cancellation is observed
// before handing the operation to the VK client.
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
