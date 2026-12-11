package vk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"os/exec"
	"slices"
	"strings"

	"github.com/telegram-vk-migrator/internal/domain"
)

// smallCommentPhotoJPEG вычисляет точный JPEG-эталон подтверждённого профиля VK.
func smallCommentPhotoJPEG(ctx context.Context, data []byte) (string, bool) {
	if len(data) > maxPhotoBytes || ctx.Err() != nil {
		return "", false
	}

	info, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", false
	}

	if format != "png" || max(info.Width, info.Height) >= fullSizeMinLongEdge {
		return "", true
	}

	// Профиль проверен для 8-битного PNG. Глубина находится в первом блоке IHDR.
	if len(data) <= 24 || data[24] != 8 {
		return "", true
	}

	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", false
	}

	if opaque, ok := img.(interface{ Opaque() bool }); !ok || opaque.Opaque() {
		return "", true
	}

	var ppm bytes.Buffer
	ppm.Grow(info.Width*info.Height*3 + 32)
	fmt.Fprintf(&ppm, "P6\n%d %d\n255\n", info.Width, info.Height)
	for y := range info.Height {
		if ctx.Err() != nil {
			return "", false
		}

		for x := range info.Width {
			pixel := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			alpha := int(pixel.A)
			for _, value := range [...]uint8{pixel.R, pixel.G, pixel.B} {
				ppm.WriteByte(byte((int(value)*alpha + 255*(255-alpha) + 127) / 255))
			}
		}
	}

	cmd := exec.CommandContext(ctx, "cjpeg", "-quality", "96", "-baseline", "-sample", "2x2,1x1,1x1",
		"-dct", "int", "-optimize", "-restart", "1B")
	cmd.Stdin = &ppm
	jpeg, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return "", false
	}

	// VK записывает в JFIF плотность 72 dpi. Меняем только проверенный заголовок cjpeg.
	const jfif = "\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"
	if !bytes.HasPrefix(jpeg, []byte(jfif)) {
		return "", false
	}

	copy(jpeg[13:18], "\x01\x00\x48\x00\x48")

	return fmt.Sprintf("%x", sha256.Sum256(jpeg)), true
}

func commentPhotoJPEGHashes(ctx context.Context, receipts map[string]domain.CommentPhotoReceipt, expected []string, source func(string) []byte) map[string]string {
	hashes := make(map[string]string)
	for _, attachment := range expected {
		id := commentAttachmentIdentity(attachment)
		if !strings.HasPrefix(id, "photo") {
			continue
		}

		if _, exists := hashes[id]; exists || ctx.Err() != nil {
			return nil
		}

		if white := receipts[id].WhiteRasterV1; white != nil && *white == "" {
			hashes[id] = ""

			continue
		}

		hash, ok := smallCommentPhotoJPEG(ctx, source(id))
		if !ok {
			return nil
		}

		hashes[id] = hash
	}

	return hashes
}

func exactCommentJPEGCopy(hashes, whiteRasters map[string]string, refs, uploads [][]domain.PhotoFingerprint, position int, id string, actual []domain.PhotoFingerprint) bool {
	match := func(hash string) bool {
		return hash != "" && slices.ContainsFunc(actual, func(fingerprint domain.PhotoFingerprint) bool {
			return fingerprint.FileSHA256 == hash
		})
	}

	if !match(hashes[id]) {
		return false
	}

	for otherID, hash := range hashes {
		if otherID == id {
			continue
		}

		if match(hash) || fingerprintsMatch([]domain.PhotoFingerprint{{RasterV2: whiteRasters[otherID]}}, actual) {
			return false
		}
	}

	for i := range refs {
		if i != position && (fingerprintsMatch(refs[i], actual) || fingerprintsMatch(uploads[i], actual)) {
			return false
		}
	}

	return true
}
