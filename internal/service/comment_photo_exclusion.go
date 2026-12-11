package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type commentPhotoSource interface {
	CommentPhotoID(context.Context, int64, int, int, int) (int64, error)
}

func commentPhotoExclusion(ctx context.Context, repo commentRepository, id int64) (repository.CommentPhotoExclusion, error) {
	if stored, ok := repo.(*repository.CommentRepository); ok {
		return stored.CommentPhotoExclusion(ctx, id)
	}

	return repository.CommentPhotoExclusion{}, nil
}

func (s *MigrationService) commentPhotoID(ctx context.Context, post *domain.Post, comment *domain.Comment, slot string) (int64, error) {
	var message, index int
	if n, err := fmt.Sscanf(slot, "%d:%d", &message, &index); err != nil || n != 2 || message <= 0 ||
		index < 0 || slot != fmt.Sprintf("%d:%d", message, index) ||
		(message != comment.TelegramMessageID && !slices.Contains(comment.TelegramAlbumIDs, message)) ||
		comment.TelegramMediaThreadID <= 0 {
		return 0, errors.New("slot does not belong to the requested Telegram comment")
	}

	source, ok := s.tgClient.(commentPhotoSource)
	if !ok {
		return 0, errors.New("Telegram client cannot identify comment photo")
	}

	return source.CommentPhotoID(ctx, post.TelegramChannelID, comment.TelegramMediaThreadID, message, index)
}

func (s *MigrationService) verifyExcludedCommentPhoto(ctx context.Context, post *domain.Post, comment *domain.Comment, exclusion repository.CommentPhotoExclusion) error {
	id, err := s.commentPhotoID(ctx, post, comment, exclusion.Slot)
	if err != nil {
		return err
	}

	if id != exclusion.PhotoID {
		return errors.New("Telegram photo identity changed after exclusion approval")
	}

	return nil
}

// ManageCommentPhoto применяет ручное разрешение либо восстанавливает ранее исключённое фото.
func (s *MigrationService) ManageCommentPhoto(ctx context.Context, mapping domain.ChannelMapping, postID, vkPostID, commentID int64, messageID int, slot, reason string, restore bool) error {
	post, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, messageID)
	if err != nil {
		return err
	}

	if post.ID != postID || post.VKPostID != vkPostID || vkPostID <= 0 {
		return errors.New("comment exclusion post identity mismatch")
	}

	locked, unlock, err := s.commentRepo.LockPost(ctx, post.ID)
	if err != nil {
		return err
	}
	defer unlock()

	repo, ok := locked.(*repository.CommentRepository)
	if !ok {
		return errors.New("comment repository cannot manage photo exclusions")
	}

	comments, err := repo.GetAllByPostID(ctx, post.ID)
	if err != nil {
		return err
	}

	for _, comment := range comments {
		if comment.ID != commentID {
			continue
		}

		if comment.VKPublicationPending || comment.VKRepairAttachment != "" {
			return errors.New("comment has an unresolved VK publication or repair")
		}

		if restore {
			return s.restoreCommentPhoto(ctx, repo, post, comment, mapping, slot)
		}

		reason = strings.TrimSpace(reason)
		if reason == "" || comment.VKCommentID > 0 || len(comment.VKCommentIDs) != 0 || comment.VKAttachment != "" {
			return errors.New("exclusion requires a reason and a comment without an existing publication or saved part plan")
		}

		photoID, err := s.commentPhotoID(ctx, post, comment, slot)
		if err != nil {
			return err
		}

		if err := repo.ExcludeCommentPhoto(ctx, comment.ID, post.ID, repository.CommentPhotoExclusion{
			Slot: slot, PhotoID: photoID, Reason: reason, Position: -1,
		}); err != nil {
			return err
		}

		s.log.Info("Comment photo exclusion approved", "comment_id", comment.ID, "slot", slot)

		return nil
	}

	return errors.New("comment does not belong to the requested post")
}

func (s *MigrationService) restoreCommentPhoto(ctx context.Context, repo *repository.CommentRepository, post *domain.Post, comment *domain.Comment,
	mapping domain.ChannelMapping, slot string) error {
	exclusion, err := repo.CommentPhotoExclusion(ctx, comment.ID)
	if err != nil {
		return err
	}

	if exclusion.Slot != slot || exclusion.Position < 0 {
		return errors.New("no processed exclusion for the requested slot")
	}

	if exclusion.Restored {
		return nil
	}

	if comment.Status != domain.StatusCompleted {
		return errors.New("let the comment finish migration before restoring its photo")
	}

	if err := repo.CheckCommentMediaUploads(ctx, comment.ID); err != nil {
		return err
	}

	if err := s.verifyExcludedCommentPhoto(ctx, post, comment, exclusion); err != nil {
		return err
	}

	ids := comment.VKCommentIDs
	if len(ids) == 0 && comment.VKCommentID > 0 {
		ids = []int64{comment.VKCommentID}
	}

	if len(ids) == 0 {
		if err := checkCommentChronology(ctx, repo, post.ID, comment); err != nil {
			return err
		}

		return repo.FinishCommentPhotoRestore(ctx, comment.ID, "", "", true)
	}

	var previous []string
	if comment.VKAttachment != "" {
		previous = strings.Split(comment.VKAttachment, ",")
	}

	partIndex := len(ids) - 1
	start := partIndex * vkMaxAttachmentsPerComment
	end := len(previous)
	if len(exclusion.Parts) > 0 {
		parts, err := plannedCommentParts(ctx, repo, comment.ID, "", "", previous, 0, "")
		if err != nil {
			return err
		}

		partIndex = exclusion.Position / vkMaxAttachmentsPerComment
		if len(ids) != len(parts) || partIndex >= len(parts) {
			return errors.New("restoration requires an existing VK part for the excluded photo")
		}

		start = parts[partIndex].AttachmentStart
		end = start + len(parts[partIndex].Attachments)
	}

	if exclusion.Position < start || exclusion.Position > end || start > end ||
		end-start >= vkMaxAttachmentsPerComment {
		return errors.New("restoration would repartition published VK comments")
	}

	vkID := ids[partIndex]
	if id, _, err := s.postRepo.LinkRepairRecord(ctx, mapping, post.VKPostID, vkID); err != nil || id != post.ID {
		return errors.Join(errors.New("comment changed or has pending edits"), err)
	}

	client, ok := s.vkClient.(interface {
		ReadCommentPhotoRestoreState(context.Context, int64, int64, int64) (string, string, error)
	})
	if !ok {
		return errors.New("VK client cannot read published comment")
	}

	text, state, err := client.ReadCommentPhotoRestoreState(ctx, post.VKGroupID, post.VKPostID, vkID)
	if err != nil {
		return err
	}

	if exclusion.VKState != "" && exclusion.VKState != state {
		return errors.New("comment text or reply changed since photo restoration started")
	}

	photoCtx := func(attachments []string) (context.Context, error) {
		withReceipts, err := commentPhotoContext(ctx, repo, comment.ID, attachments)

		if err != nil {
			return nil, err
		}

		return vk.WithSavedCommentPhotoSource(withReceipts, func(ctx context.Context, attachment string) ([]byte, error) {
			return s.savedCommentPhoto(ctx, repo, post, comment, attachment)
		}), nil
	}
	checkCtx, err := photoCtx(previous[start:end])
	if err != nil {
		return err
	}

	oldErr := s.vkClient.VerifyComment(checkCtx, post.VKGroupID, post.VKPostID, vkID, previous[start:end]...)
	attachment, err := repo.CommentMediaUpload(ctx, comment.ID, slot)
	if err != nil {
		return err
	}

	if attachment == "" {
		if oldErr != nil {
			return oldErr
		}

		attachment, err = s.commentMediaAttachment(ctx, repo, post.VKGroupID, comment.ID, slot, func() (*telegram.DownloadedFile, error) {
			return s.downloadExcludedCommentPhoto(ctx, post, comment, exclusion)
		})
		if err != nil {
			return err
		}
	}

	if !strings.HasPrefix(attachment, "photo") || slices.Contains(previous, attachment) {
		return errors.New("invalid or duplicate restored photo receipt")
	}

	desired := slices.Insert(slices.Clone(previous), exclusion.Position, attachment)
	editCtx, err := photoCtx(desired[start : end+1])
	if err != nil {
		return err
	}

	if err := repo.SaveCommentPhotoRestoreState(ctx, comment.ID, state); err != nil {
		return err
	}

	if oldErr != nil {
		if err := s.vkClient.VerifyComment(editCtx, post.VKGroupID, post.VKPostID, vkID, desired[start:end+1]...); err != nil {
			return errors.Join(oldErr, err)
		}
	} else if err := s.vkClient.RestoreCommentAttachments(editCtx, post.VKGroupID, post.VKPostID, vkID, text, text, desired[start:end+1]...); err != nil {
		return err
	}

	if _, current, err := client.ReadCommentPhotoRestoreState(ctx, post.VKGroupID, post.VKPostID, vkID); err != nil || current != state {
		return errors.Join(errors.New("VK did not confirm unchanged comment text and reply"), err)
	}

	return repo.FinishCommentPhotoRestore(ctx, comment.ID, comment.VKAttachment, strings.Join(desired, ","), false)
}

func (s *MigrationService) downloadExcludedCommentPhoto(ctx context.Context, post *domain.Post, comment *domain.Comment, exclusion repository.CommentPhotoExclusion) (*telegram.DownloadedFile, error) {
	var message, index int
	_, _ = fmt.Sscanf(exclusion.Slot, "%d:%d", &message, &index)
	ctx = telegram.WithCommentPhotoPin(ctx, message, index, exclusion.PhotoID)

	var file *telegram.DownloadedFile
	position := 0
	err := s.tgClient.VisitCommentAttachments(ctx, post.TelegramChannelID, comment.TelegramMediaThreadID,
		message, vkMaxAttachments, s.cfg.MaxFileSizeBytes(), func(download func() (*telegram.DownloadedFile, error)) error {
			current := position
			position++
			if current != index {
				return nil
			}

			var err error
			file, err = download()

			return err
		})
	if err != nil {
		return nil, err
	}

	if file == nil || file.Type != domain.MediaTypePhoto {
		return nil, errors.New("excluded slot is no longer a photo")
	}

	return prepareUploadPhoto(ctx, file)
}
