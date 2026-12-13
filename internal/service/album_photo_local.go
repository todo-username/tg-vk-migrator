package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

type albumPhotoLocalFileKey struct{}

// WithAlbumPhotoLocalFile задаёт проверенный оператором исходник только для текущего восстановления.
func WithAlbumPhotoLocalFile(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, albumPhotoLocalFileKey{}, path)
}

func albumPhotoLocalFile(ctx context.Context) string {
	path, _ := ctx.Value(albumPhotoLocalFileKey{}).(string)

	return path
}

func readAlbumLocalPhoto(ctx context.Context, path string, maxBytes int64) (*telegram.DownloadedFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	limit := int64(photoMaxInputBytes)
	if maxBytes > 0 {
		limit = min(limit, maxBytes)
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat local album photo: %w", err)
	}

	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return nil, errors.New("local album photo must be a non-empty regular file within the size limit")
	}

	input, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open local album photo: %w", err)
	}
	defer input.Close()

	info, err = input.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat opened local album photo: %w", err)
	}

	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return nil, errors.New("local album photo must be a non-empty regular file within the size limit")
	}

	data, err := io.ReadAll(io.LimitReader(photoReader{ctx, input}, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read local album photo: %w", err)
	}

	if len(data) == 0 || int64(len(data)) > limit {
		return nil, errors.New("local album photo is empty or exceeds the size limit")
	}

	mime := http.DetectContentType(data)
	var name string
	switch mime {
	case "image/jpeg":
		name = "album-photo.jpg"
	case "image/png":
		name = "album-photo.png"
	default:
		return nil, errors.New("local album photo must be JPEG or PNG")
	}

	return &telegram.DownloadedFile{Type: domain.MediaTypePhoto, Data: data, FileName: name, MimeType: mime}, nil
}
