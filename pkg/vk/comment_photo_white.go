package vk

import (
	"bytes"
	"context"
	"image"
	"image/draw"
	"slices"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
)

type savedCommentPhotoSourceKey struct{}

// WithSavedCommentPhotoSource возвращает подготовленные байты ранее загруженного фото для сверки с квитанцией.
func WithSavedCommentPhotoSource(ctx context.Context, load func(context.Context, string) ([]byte, error)) context.Context {
	return context.WithValue(ctx, savedCommentPhotoSourceKey{}, load)
}

// smallWhitePhotoRaster вычисляет альтернативный точный эталон, сохраняя исходные байты загрузки.
func smallWhitePhotoRaster(ctx context.Context, data []byte) *string {
	if len(data) > maxPhotoBytes || ctx.Err() != nil {
		return nil
	}

	info, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil
	}

	whiteRaster := ""
	if format != "png" || max(info.Width, info.Height) >= fullSizeMinLongEdge {
		return &whiteRaster
	}

	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}

	if opaque, ok := img.(interface{ Opaque() bool }); !ok || opaque.Opaque() {
		return &whiteRaster
	}

	bounds := img.Bounds()
	var composed draw.Image
	switch img.(type) {
	case *image.NRGBA64, *image.RGBA64:
		composed = image.NewRGBA64(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	default:
		composed = image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	}

	draw.Draw(composed, composed.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(composed, composed.Bounds(), img, bounds.Min, draw.Over)
	whiteRaster = photoRasterSHA256(ctx, composed, info.Width, info.Height)
	if whiteRaster == "" {
		return nil
	}

	return &whiteRaster
}

// trustedCommentPhotoSources сверяет восстановленные байты с квитанцией и переиспользует их между проверками.
func trustedCommentPhotoSources(ctx context.Context, receipts map[string]domain.CommentPhotoReceipt) func(string) []byte {
	load, _ := ctx.Value(savedCommentPhotoSourceKey{}).(func(context.Context, string) ([]byte, error))
	cache := make(map[string][]byte)

	return func(id string) []byte {
		if ctx.Err() != nil || load == nil || receipts[id].Upload == (domain.PhotoFingerprint{}) {
			return nil
		}

		if data, ok := cache[id]; ok {
			return data
		}

		cache[id] = nil
		data, err := load(ctx, id)
		if err != nil {
			return nil
		}

		fingerprint := photoFingerprint(ctx, data, 0, 0)
		if !fingerprintsMatch([]domain.PhotoFingerprint{receipts[id].Upload}, []domain.PhotoFingerprint{fingerprint}) {
			return nil
		}

		cache[id] = data

		return data
	}
}

// commentPhotoWhiteRasters собирает эталоны для всей части, чтобы исключить неоднозначность совпадения.
func commentPhotoWhiteRasters(ctx context.Context, receipts map[string]domain.CommentPhotoReceipt, expected []string, source func(string) []byte) map[string]string {
	rasters := make(map[string]string)

	for _, attachment := range expected {
		if ctx.Err() != nil {
			return nil
		}

		id := commentAttachmentIdentity(attachment)
		if !strings.HasPrefix(id, "photo") {
			continue
		}

		if _, exists := rasters[id]; exists {
			return nil
		}

		receipt := receipts[id]
		white := receipt.WhiteRasterV1
		if white == nil {
			if data := source(id); data != nil {
				white = smallWhitePhotoRaster(ctx, data)
			}
		}

		if white == nil {
			return nil
		}

		rasters[id] = *white
	}

	return rasters
}

func exactWhiteCopy(rasters map[string]string, receipts map[string]domain.CommentPhotoReceipt, expected string, actual []domain.PhotoFingerprint) bool {
	match := func(hash string) bool {
		return hash != "" && slices.ContainsFunc(actual, func(fingerprint domain.PhotoFingerprint) bool {
			return fingerprint.RasterV2 == hash
		})
	}

	if !match(rasters[expected]) {
		return false
	}

	for id, hash := range rasters {
		if id == expected {
			continue
		}

		receipt := receipts[id]
		if match(hash) || fingerprintsMatch([]domain.PhotoFingerprint{receipt.Upload}, actual) || fingerprintsMatch(receipt.FullSize, actual) {
			return false
		}
	}

	return true
}
