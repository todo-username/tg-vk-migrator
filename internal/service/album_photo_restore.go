package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type albumPhotoEditor interface {
	RestoreWallPhotoOrder(context.Context, int64, int64, bool, []string, []string) error
}

// RestoreAlbumPhoto возвращает вручную исключённое фото в существующую публикацию.
func (s *MigrationService) RestoreAlbumPhoto(ctx context.Context, mapping domain.ChannelMapping, messageID int, mediaID, vkPostID int64) error {
	editor, ok := s.vkClient.(albumPhotoEditor)
	if !ok {
		return errors.New("VK client does not support album restoration")
	}

	mediaRepo, ok := s.mediaRepo.(*repository.MediaRepository)
	if !ok {
		return errors.New("media repository does not support album restoration")
	}

	post, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, messageID)
	if err != nil {
		return err
	}

	if post.VKPostID != vkPostID || post.GroupedID == 0 || post.HasPoll || post.Poll != nil || post.VKPollAttachment != "" {
		return errors.New("expected an existing VK album without a poll")
	}

	_, unlock, err := s.commentRepo.LockPost(ctx, post.ID)
	if err != nil {
		return err
	}
	defer unlock()

	id, carousel, err := s.postRepo.LinkRepairRecord(ctx, mapping, vkPostID, 0)
	if err != nil || id != post.ID {
		return errors.Join(errors.New("album changed, is incomplete or has a pending edit"), err)
	}

	list, err := mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil {
		return err
	}

	if len(list) != post.MediaCount || len(list) < 2 || len(list) > vkMaxAttachments {
		return errors.New("album media list is incomplete or out of bounds")
	}

	var target *domain.Media
	var previous []string
	var position int
	for i, item := range list {
		if item.VKUploadPending || (item.TelegramFileType != domain.MediaTypePhoto && item.TelegramFileType != domain.MediaTypeVideo) {
			return fmt.Errorf("media %d is not photo or video or has an unresolved VK upload", item.ID)
		}

		if item.ID == mediaID && item.TelegramFileType == domain.MediaTypePhoto && item.ExclusionReason != "" {
			target, position = item, i

			continue
		}

		if item.Excluded || item.Status != domain.StatusCompleted || item.VKAttachmentType != item.TelegramFileType || item.VKAttachmentID == "" {
			return fmt.Errorf("album media %d has no confirmed VK attachment", item.ID)
		}

		previous = append(previous, item.VKAttachmentType+item.VKAttachmentID)
	}

	if target == nil {
		return errors.New("the specified media has no exclusion in this album")
	}

	if !target.Excluded {
		return nil
	}

	review := vk.AlbumReview(ctx)
	if review != nil {
		review.Channel, review.Post, review.Media = mapping.TelegramChannelID, messageID, mediaID
		review.Message, review.Position = target.TelegramMessageID, position
	}

	if target.VKAttachmentID == "" {
		if err := editor.RestoreWallPhotoOrder(ctx, mapping.VKGroupID, vkPostID, carousel, previous, nil); err != nil {
			return err
		}

		if review != nil && review.Confirmation == "" {
			return nil
		}

		var file *telegram.DownloadedFile
		if path := albumPhotoLocalFile(ctx); path != "" {
			file, err = readAlbumLocalPhoto(ctx, path, s.cfg.MaxFileSizeBytes())
			if err != nil {
				return err
			}

			s.log.Info("Using manually supplied album photo", "media_id", target.ID,
				"message_id", target.TelegramMessageID, "sha256", fmt.Sprintf("%x", sha256.Sum256(file.Data)))
		} else {
			download := s.tgClient.PostMediaDownloader(mapping.TelegramChannelID, []int{target.TelegramMessageID})
			file, err = s.downloadPostMedia(ctx, target, download)
			if err != nil {
				return err
			}
		}

		if file.Type != domain.MediaTypePhoto {
			return errors.New("Telegram attachment is no longer a photo")
		}

		file, err = prepareUploadPhoto(ctx, file)
		if err != nil {
			return err
		}

		target.VKAttachmentType, target.VKAttachmentID, err = s.savePostMedia(ctx, post, target, file)
		if err != nil {
			return err
		}
	}

	if target.VKAttachmentType != domain.MediaTypePhoto || target.VKAttachmentID == "" {
		return errors.New("missing VK receipt for the restored photo")
	}

	attachment := target.VKAttachmentType + target.VKAttachmentID
	desired := slices.Insert(slices.Clone(previous), position, attachment)
	if err := editor.RestoreWallPhotoOrder(ctx, mapping.VKGroupID, vkPostID, carousel, previous, desired); err != nil {
		return err
	}

	if review != nil && review.Confirmation == "" {
		return nil
	}

	if err := mediaRepo.MarkAlbumPhotoRestored(ctx, target.ID, target.VKAttachmentID); err != nil {
		return err
	}

	s.log.Info("Excluded album photo restored", "post_id", post.ID, "media_id", mediaID, "vk_post_id", vkPostID, "position", position+1)

	return nil
}
