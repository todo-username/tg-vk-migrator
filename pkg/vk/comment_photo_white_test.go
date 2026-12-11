package vk

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
)

func TestSmallWhitePhotoRasterRequiresExactOpaquePixels(t *testing.T) {
	transparent := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	transparent.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 128})
	opaque := image.NewRGBA(transparent.Bounds())
	opaque.SetRGBA(0, 0, color.RGBA{R: 255, G: 127, B: 127, A: 255})
	opaque.SetRGBA(1, 0, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	var input, expected bytes.Buffer
	if err := png.Encode(&input, transparent); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&expected, opaque); err != nil {
		t.Fatal(err)
	}
	upload := photoFingerprint(t.Context(), input.Bytes(), 0, 0)
	original := bytes.Clone(input.Bytes())

	white := smallWhitePhotoRaster(t.Context(), input.Bytes())
	expectedRaster := photoFingerprint(t.Context(), expected.Bytes(), 0, 0)
	remaining := photoFingerprint(t.Context(), input.Bytes(), 0, 0)
	opaqueWhite := smallWhitePhotoRaster(t.Context(), expected.Bytes())

	if white == nil || *white != expectedRaster.RasterV2 || *white == upload.RasterV2 ||
		opaqueWhite == nil || *opaqueWhite != "" || upload != remaining || !bytes.Equal(input.Bytes(), original) {
		t.Fatal("white proof should match only the exact opaque raster and leave upload bytes unchanged")
	}
}

func TestCommentPhotoWhiteRastersRespectCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	white := "fixture"
	receipts := map[string]domain.CommentPhotoReceipt{"photo7_17": {WhiteRasterV1: &white}, "photo7_18": {
		Upload: domain.PhotoFingerprint{FileSHA256: "fixture"},
	}}
	loads := 0
	ctx = WithSavedCommentPhotoSource(ctx, func(context.Context, string) ([]byte, error) {
		loads++
		return nil, ctx.Err()
	})

	result := commentPhotoWhiteRasters(ctx, receipts, []string{"photo7_17", "photo7_18"}, trustedCommentPhotoSources(ctx, receipts))

	if result != nil || loads != 0 {
		t.Fatalf("cancelled verification: result=%v, source reads=%d", result, loads)
	}
}
