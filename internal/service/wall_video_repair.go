package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type WallVideoRepair struct {
	PostMessage    int
	MediaMessage   int
	PostID         int64
	MediaID        int64
	WallVideo      string
	LocalFile      string
	Adopt          bool
	ConfirmMissing bool
}

type wallVideoEditor interface {
	CheckWallVideo(context.Context, string, bool) (string, error)
	ReadWallVideoSlot(context.Context, int64, int64, []string, int) (string, bool, error)
	ReplaceWallVideo(context.Context, int64, int64, []string, int, string, string, bool) error
}

type wallVideoRepairRepository interface {
	mediaRepository
	FinishWallVideoRepair(context.Context, int64, string, string, string) error
}

// RepairWallVideo восстанавливает одно видео существующего поста или сверяет ручную замену.
func (s *MigrationService) RepairWallVideo(ctx context.Context, mapping domain.ChannelMapping, request WallVideoRepair) error {
	editor, editorOK := s.vkClient.(wallVideoEditor)
	repo, repoOK := s.mediaRepo.(wallVideoRepairRepository)
	if !editorOK || !repoOK {
		return errors.New("wall video repair is unavailable")
	}
	if vk.WallVideoIdentity(request.WallVideo) != request.WallVideo || request.WallVideo == "" {
		return errors.New("specify the exact wall video as video<owner_id>_<video_id> without its access key")
	}

	post, err := s.postRepo.GetByTelegramMessage(ctx, mapping.TelegramChannelID, mapping.VKGroupID, request.PostMessage)
	if err != nil {
		return err
	}
	if post.VKPostID != request.PostID {
		return errors.New("VK post does not match the saved Telegram mapping")
	}

	_, unlock, err := s.commentRepo.LockPost(ctx, post.ID)
	if err != nil {
		return err
	}
	defer unlock()

	id, carousel, err := s.postRepo.LinkRepairRecord(ctx, mapping, request.PostID, 0)
	if err != nil || id != post.ID {
		return errors.Join(vk.ErrLinkRepairStateConflict, err)
	}

	list, err := repo.GetByPostID(ctx, id)
	if err != nil {
		return err
	}
	if len(list) != post.MediaCount {
		return vk.ErrLinkRepairStateConflict
	}

	target, refs, position, err := wallVideoRepairSlot(list, request)
	if err != nil {
		return err
	}
	if post.VKPollAttachment != "" {
		refs = append(refs, post.VKPollAttachment)
	}

	return s.repairWallVideoSlot(ctx, editor, repo, mapping.VKGroupID, request, target, refs, position, carousel)
}

func wallVideoRepairSlot(list []*domain.Media, request WallVideoRepair) (*domain.Media, []string, int, error) {
	var target *domain.Media
	var refs []string
	var position int
	for _, item := range list {
		if item.Excluded {
			continue
		}

		isTarget := item.ID == request.MediaID && item.TelegramMessageID == request.MediaMessage
		ref := item.VKAttachmentType + item.VKAttachmentID
		if item.Status != domain.StatusCompleted || item.VKAttachmentID == "" || (item.VKUploadPending && !isTarget) {
			return nil, nil, 0, vk.ErrLinkRepairStateConflict
		}
		if isTarget {
			if item.TelegramFileType != domain.MediaTypeVideo || vk.WallVideoIdentity(ref) == "" {
				return nil, nil, 0, vk.ErrLinkRepairStateConflict
			}

			target, position = item, len(refs)
		}

		refs = append(refs, ref)
	}
	if target == nil {
		return nil, nil, 0, vk.ErrLinkRepairStateConflict
	}

	return target, refs, position, nil
}

func (s *MigrationService) repairWallVideoSlot(ctx context.Context, editor wallVideoEditor, repo wallVideoRepairRepository,
	groupID int64, request WallVideoRepair, target *domain.Media, refs []string, position int, carousel bool) error {
	current, editable, err := editor.ReadWallVideoSlot(ctx, groupID, request.PostID, refs, position)
	if err != nil {
		return err
	}

	currentID := vk.WallVideoIdentity(current)
	savedID := vk.WallVideoIdentity("video" + target.VKAttachmentID)
	reservation := target.VKVideoReservation
	switch {
	case request.Adopt:
		if currentID != request.WallVideo || target.VKUploadPending {
			return vk.ErrLinkRepairStateConflict
		}
	case target.VKUploadPending:
		if reservation == "" {
			return fmt.Errorf("unknown VK upload result for media %d: %w", target.ID, vk.ErrLinkRepairStateConflict)
		}
		if currentID != request.WallVideo && currentID != vk.WallVideoIdentity("video"+reservation) {
			return vk.ErrLinkRepairStateConflict
		}
	case currentID == savedID && currentID != request.WallVideo:
		// После завершённого восстановления сверяем сохранённое вложение ещё раз.
		_, err := editor.CheckWallVideo(ctx, current, false)

		return err
	case currentID != request.WallVideo:
		return vk.ErrLinkRepairStateConflict
	default:
		if !editable {
			return errors.New("VK did not confirm permission to edit the post")
		}

		if _, err := editor.CheckWallVideo(ctx, current, false); !errors.Is(err, vk.ErrWallVideoDeleted) &&
			!(request.ConfirmMissing && errors.Is(err, vk.ErrWallVideoMissing)) {
			return errors.Join(errors.New("replacement requires independently confirmed unavailability of the current video"), err)
		}

		reservation, err = s.uploadWallVideoReplacement(ctx, repo, groupID, target, request.LocalFile)
		if err != nil {
			return err
		}
	}

	candidate := current
	if reservation != "" {
		candidate = "video" + reservation
	}

	ready, err := editor.CheckWallVideo(ctx, candidate, true)
	if err != nil {
		return err
	}
	if err := editor.ReplaceWallVideo(ctx, groupID, request.PostID, refs, position, currentID, ready, carousel); err != nil {
		return err
	}

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	return repo.FinishWallVideoRepair(saveCtx, target.ID, target.VKAttachmentID, reservation, strings.TrimPrefix(ready, "video"))
}

func (s *MigrationService) uploadWallVideoReplacement(ctx context.Context, repo wallVideoRepairRepository, groupID int64,
	target *domain.Media, path string) (string, error) {
	if path == "" {
		return "", errors.New("a trusted local source is required for a new upload")
	}

	source, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer source.Close()

	maxBytes := s.cfg.MaxFileSizeBytes()
	if maxBytes <= 0 {
		maxBytes = math.MaxInt64 - 1
	}
	info, err := source.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxBytes {
		return "", errors.New("local replacement must be a nonempty regular file within MAX_FILE_SIZE_MB")
	}

	data, err := io.ReadAll(io.LimitReader(source, maxBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > maxBytes {
		return "", errors.New("local replacement exceeds MAX_FILE_SIZE_MB")
	}

	file := &telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: filepath.Base(path), Data: data}
	_, id, err := s.recordMediaUpload(ctx, groupID, file,
		func(ctx context.Context) error {
			return repo.BeginMediaUpload(ctx, target.ID, target.VKAttachmentType, target.VKAttachmentID)
		},
		func(ctx context.Context) error { return repo.CancelMediaUpload(ctx, target.ID) },
		func(ctx context.Context, ref string) error {
			return repo.SaveMediaVideoReservation(ctx, target.ID, ref)
		},
		func(ctx context.Context, _, ref string) error {
			return repo.SaveMediaVideoReservation(ctx, target.ID, ref)
		})

	return id, err
}
