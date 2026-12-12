package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/vk"
	"github.com/telegram-vk-migrator/pkg/vkid"
)

// AdoptDocumentGIF проверяет готовый GIF и фиксирует его без публикации комментария.
func AdoptDocumentGIF(ctx context.Context, comments *repository.CommentRepository, journal *DocumentJournal,
	target DocumentCaptchaTarget, owner, id int, original, active *vkid.Token,
	verifyUser func(context.Context, *vkid.Token) error,
	verifyGIF func(context.Context, vk.DocumentSaveState) (string, error)) error {
	if target.Channel == 0 || target.Group <= 0 || target.Post <= 0 || target.VKPost <= 0 ||
		target.Comment <= 0 || target.TGPost <= 0 || target.TGMedia <= 0 || target.Index < 0 ||
		owner == 0 || id <= 0 || original.UserID <= 0 || original.ClientID == "" ||
		original.UserID != active.UserID || original.ClientID != active.ClientID ||
		(int64(owner) != -target.Group && int64(owner) != original.UserID) {
		return errors.New("document target, owner or VK ID authorization does not match")
	}

	locked, unlock, err := comments.LockPost(ctx, target.Post)
	if err != nil {
		return err
	}
	defer unlock()
	repo := locked.(*repository.CommentRepository)

	slot := fmt.Sprintf("%d:%d", target.TGMedia, target.Index)
	document := fmt.Sprintf("%d_%d", owner, id)
	sealed, err := repo.ReadDocumentSaveForExport(ctx, target.Channel, target.Group, target.Post,
		target.VKPost, target.Comment, target.TGPost, target.TGMedia, slot)
	if errors.Is(err, repository.ErrVKUploadPending) {
		return repo.CheckCommentDocumentAdoption(ctx, target.Channel, target.Group, target.Post,
			target.VKPost, target.Comment, target.TGPost, target.TGMedia, slot, document)
	}
	if err != nil {
		return err
	}

	rows, err := repo.GetAllByPostID(ctx, target.Post)
	if err != nil {
		return err
	}
	var comment *domain.Comment
	for _, row := range rows {
		if row.ID == target.Comment {
			comment = row
			break
		}
	}
	if comment == nil || comment.VKPublicationPending || comment.VKCommentID != 0 ||
		len(comment.VKCommentIDs) != 0 || comment.VKAttachment != "" || comment.VKRepairAttachment != "" ||
		(comment.Status != domain.StatusPending && comment.Status != domain.StatusFailed) {
		return errors.New("comment publication is already recorded or unresolved")
	}

	state, err := journal.open(sealed, target.Group, target.Comment, slot)
	if err != nil {
		return err
	}
	if state.Stage != "captcha" || state.ID != 0 || state.Owner != 0 ||
		state.Size <= 0 || !strings.EqualFold(filepath.Ext(state.Title), ".gif") ||
		original.AccessToken == "" || state.TokenHash != fmt.Sprintf("%x", sha256.Sum256([]byte(original.AccessToken))) {
		return errors.New("saved GIF operation is unresolved or original credential does not match")
	}
	if err := verifyUser(ctx, active); err != nil {
		return err
	}

	state.Owner, state.ID = owner, id
	attachment, err := verifyGIF(ctx, state)
	if err != nil {
		return err
	}

	return repo.AdoptCommentDocument(ctx, target.Comment, slot, sealed, document, attachment)
}
