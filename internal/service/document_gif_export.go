package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/telegram-vk-migrator/internal/repository"
)

func ExportDocumentGIF(ctx context.Context, comments *repository.CommentRepository, journal *DocumentJournal,
	target DocumentCaptchaTarget, input, output string) (string, error) {
	if target.Channel == 0 || target.Group <= 0 || target.Post <= 0 || target.VKPost <= 0 ||
		target.Comment <= 0 || target.TGPost <= 0 || target.TGMedia <= 0 || target.Index < 0 {
		return "", errors.New("exact channel, group, post, comment and slot identifiers required")
	}

	slot := fmt.Sprintf("%d:%d", target.TGMedia, target.Index)
	sealed, err := comments.ReadDocumentSaveForExport(ctx, target.Channel, target.Group, target.Post,
		target.VKPost, target.Comment, target.TGPost, target.TGMedia, slot)
	if err != nil {
		return "", fmt.Errorf("read saved operation for GIF export: %w", err)
	}

	state, err := journal.open(sealed, target.Group, target.Comment, slot)
	if err != nil {
		return "", err
	}
	digest, err := hex.DecodeString(state.Hash)
	if err != nil || len(digest) != sha256.Size || state.Size <= 0 ||
		!strings.EqualFold(filepath.Ext(state.Title), ".gif") {
		return "", errors.New("saved operation has no valid GIF reference")
	}

	data, err := os.ReadFile(input)
	if err != nil {
		return "", err
	}
	mime := http.DetectContentType(data)
	if mime != "video/mp4" && mime != "video/webm" {
		return "", errors.New("source must be an MP4 file or a WebM sticker")
	}

	gif, err := animationAsGIF(ctx, data, mime == "video/webm")
	if err != nil {
		return "", err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(gif))
	if len(gif) != state.Size || !strings.EqualFold(hash, state.Hash) {
		return "", fmt.Errorf("GIF mismatch: expected size=%d sha256=%s; actual size=%d sha256=%s",
			state.Size, state.Hash, len(gif), hash)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	file, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(gif)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", errors.Join(err, os.Remove(output))
	}

	return fmt.Sprintf("name=%q size=%d sha256=%s", state.Title, state.Size, hash), nil
}
