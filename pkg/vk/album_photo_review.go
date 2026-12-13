package vk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/domain"
)

type albumReviewKey struct{}

// AlbumPhotoReview действует только в рамках одного запуска восстановления альбома.
type AlbumPhotoReview struct {
	Confirmation            string
	Channel, Media          int64
	Post, Message, Position int
	Copies                  []string
	State                   string
}

func WithAlbumPhotoReview(ctx context.Context, review *AlbumPhotoReview) context.Context {
	return context.WithValue(ctx, albumReviewKey{}, review)
}

func AlbumReview(ctx context.Context) *AlbumPhotoReview {
	review, _ := ctx.Value(albumReviewKey{}).(*AlbumPhotoReview)

	return review
}

// Ручное соответствие допустимо только при подтверждённой недоступности исходника.
// При сетевой ошибке или CAPTCHA прерываем сверку.
func (c *Client) albumSourceMissing(ctx context.Context, ref string) (bool, error) {
	photos, err := c.api.PhotosGetByID(api.Params{"photos": strings.TrimPrefix(ref, "photo"), "photo_sizes": true}.WithContext(ctx))
	if errors.Is(err, api.ErrAccess) || errors.Is(err, api.ErrNotFound) || errors.Is(err, api.ErrAccessAlbum) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("cannot check album source photo: %w", err)
	}

	if len(photos) == 0 {
		return true, nil
	}

	if len(photos) != 1 || photos[0].ToAttachment() != repairIdentity(ref) {
		return false, ErrLinkRepairStateConflict
	}

	return false, nil
}

// Состояние относится к прежнему составу альбома. Новое фото всегда проверяется отдельно
// по настоящей квитанции, в том числе при повторе после потери ответа.
func (c *Client) reviewAlbumCopies(ctx context.Context, review *AlbumPhotoReview, group, post int64, carousel bool,
	s linkRepairSnapshot, previous, desired []string) (context.Context, error) {
	already := len(desired) > 0 && len(s.attachments) == len(desired)
	if review.Position < 0 || review.Position > len(previous) || !already && len(s.attachments) != len(previous) {
		return ctx, ErrLinkRepairStateConflict
	}

	expected := previous
	if len(desired) > 0 {
		if !slices.EqualFunc(slices.Delete(slices.Clone(desired), review.Position, review.Position+1), previous, sameWallAlbumAttachment) {
			return ctx, ErrLinkRepairStateConflict
		}

		if already {
			expected = desired
		}
	}

	receipts := make(map[string]domain.CommentPhotoReceipt)
	var copies, evidence []string
	for i, ref := range previous {
		j := i
		if already && i >= review.Position {
			j++
		}

		source, published := repairIdentity(ref), repairIdentity(s.attachments[j])
		evidence = append(evidence, source, s.types[j], published)
		if source == published {
			continue
		}

		if !strings.HasPrefix(source, "photo") || s.types[j] != "photo" {
			return ctx, ErrLinkRepairStateConflict
		}

		missing, err := c.albumSourceMissing(ctx, ref)
		if err != nil {
			return ctx, err
		}

		if !missing {
			continue
		}

		photo := s.post.Attachments[j].Photo
		if int64(s.post.FromID) != -group || int64(photo.OwnerID) != -group || photo.AlbumID != -7 || photo.ID <= 0 {
			return ctx, ErrLinkRepairStateConflict
		}

		prints := c.photoFingerprints(ctx, fullSizeRenditions(photo))
		if len(prints) == 0 || prints[0].RasterV2 == "" {
			return ctx, errors.New("cannot verify full-size published album photo")
		}

		// Только для текущей сверки. Отпечаток копии не записываем в квитанцию загрузки.
		receipts[source] = domain.CommentPhotoReceipt{FullSize: prints[:1]}
		evidence = append(evidence, prints[0].RasterV2)
		copies = append(copies, fmt.Sprintf("%d: %s -> %s", j+1, source, published))
	}

	if len(copies) == 0 {
		return ctx, errors.New("no unavailable album sources; use automatic verification")
	}

	ctx = WithCommentPhotoReceipts(ctx, receipts)
	if err := c.verifyRepairAttachments(ctx, group, s, expected); err != nil {
		return ctx, err
	}

	s.attachments = evidence
	scope := fmt.Sprintf("%d/%d/%d/%d/%d", review.Channel, review.Post, review.Media, review.Message, review.Position)
	state := s.state(group, post, 0, s.text, scope, carousel)
	review.Copies, review.State = copies, state
	if review.Confirmation != "" && review.Confirmation != review.State {
		return ctx, errors.New("album changed or confirmation invalid; repeat --preview-copies")
	}

	return ctx, nil
}
