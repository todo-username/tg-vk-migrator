package service

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
)

func TestReadAlbumLocalPhoto(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	var jpg, pngData bytes.Buffer
	if err := jpeg.Encode(&jpg, img, nil); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&pngData, img); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		data  []byte
		limit int64
		mime  string
	}{
		{"jpeg", jpg.Bytes(), 1 << 20, "image/jpeg"},
		{"png", pngData.Bytes(), 1 << 20, "image/png"},
		{"empty", nil, 1 << 20, ""},
		{"not an image", []byte("not a photo"), 1 << 20, ""},
		{"too large", jpg.Bytes(), 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "source.bin")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}

			file, err := readAlbumLocalPhoto(t.Context(), path, tc.limit)

			if tc.mime == "" {
				if err == nil {
					t.Fatal("invalid local photo accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if file.Type != domain.MediaTypePhoto || file.MimeType != tc.mime || !bytes.Equal(file.Data, tc.data) {
				t.Fatal("unexpected local photo metadata or content")
			}
			if _, err := prepareUploadPhoto(t.Context(), file); err != nil {
				t.Fatalf("prepare local photo: %v", err)
			}
		})
	}
}

func TestAlbumPhotoLocalFileContext(t *testing.T) {
	ctx := WithAlbumPhotoLocalFile(context.Background(), "/tmp/album-photo.jpg")

	if got := albumPhotoLocalFile(ctx); got != "/tmp/album-photo.jpg" {
		t.Fatalf("local path = %q", got)
	}
	if got := albumPhotoLocalFile(context.Background()); got != "" {
		t.Fatalf("unexpected default local path = %q", got)
	}
}
