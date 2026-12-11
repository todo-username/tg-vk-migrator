package vk

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
)

func TestSmallCommentPhotoJPEGRejectsIneligibleImages(t *testing.T) {
	for _, tc := range []struct {
		name string
		img  image.Image
		want bool
	}{
		{name: "opaque", img: image.NewGray(image.Rect(0, 0, 4, 4)), want: true},
		{name: "at size threshold", img: image.NewNRGBA(image.Rect(0, 0, fullSizeMinLongEdge, 4)), want: true},
		{name: "16 bit", img: image.NewNRGBA64(image.Rect(0, 0, 4, 4)), want: true},
		{name: "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var data bytes.Buffer
			if tc.img != nil {
				if err := png.Encode(&data, tc.img); err != nil {
					t.Fatal(err)
				}
			}

			hash, classified := smallCommentPhotoJPEG(t.Context(), data.Bytes())

			if hash != "" || classified != tc.want {
				t.Fatalf("hash=%q, classified=%t", hash, classified)
			}
		})
	}
}

func TestSmallCommentPhotoJPEGStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	hash, classified := smallCommentPhotoJPEG(ctx, nil)

	if hash != "" || classified {
		t.Fatalf("hash=%q, classified=%t", hash, classified)
	}
}

func TestExactCommentJPEGCopyRejectsAmbiguousEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		other  string
		white  string
		ref    domain.PhotoFingerprint
		upload domain.PhotoFingerprint
		want   bool
	}{
		{name: "unique match", other: "other", want: true},
		{name: "same JPEG", other: "jpeg"},
		{name: "same raster", white: "raster"},
		{name: "same full size", ref: domain.PhotoFingerprint{RasterV2: "raster"}},
		{name: "same upload", upload: domain.PhotoFingerprint{FileSHA256: "jpeg"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hashes := map[string]string{"photo1": "jpeg", "photo2": tc.other}
			white := map[string]string{"photo2": tc.white}
			refs := [][]domain.PhotoFingerprint{nil, {tc.ref}}
			uploads := [][]domain.PhotoFingerprint{nil, {tc.upload}}
			actual := []domain.PhotoFingerprint{{FileSHA256: "jpeg", RasterV2: "raster"}}

			match := exactCommentJPEGCopy(hashes, white, refs, uploads, 0, "photo1", actual)

			if match != tc.want {
				t.Fatalf("match=%t, want %t", match, tc.want)
			}
		})
	}
}

func TestSmallCommentPhotoJPEGFailsClosedWithoutEncoder(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}

	hash, classified := smallCommentPhotoJPEG(t.Context(), data.Bytes())

	if hash != "" || classified {
		t.Fatalf("hash=%q, classified=%t", hash, classified)
	}
}
