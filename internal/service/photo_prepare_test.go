package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"slices"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func testPhotoJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := jpeg.Encode(&out, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestUploadPhotoDimensionsAndPassthrough(t *testing.T) {
	for _, tc := range []struct {
		sum, wantWidth int
		mediaType      string
	}{
		{13999, 13299, domain.MediaTypePhoto},
		{14000, 13300, domain.MediaTypeDocument},
		{14001, 13300, domain.MediaTypeDocument},
	} {
		t.Run(fmt.Sprint(tc.sum), func(t *testing.T) {
			source := testPhotoJPEG(t, tc.sum-700, 700)
			file := &telegram.DownloadedFile{Type: tc.mediaType, FileName: "photo.jpg", Data: bytes.Clone(source)}
			var uploaded []byte
			svc := postMediaService(file, &MockVKClient{UploadPhotoFunc: func(_ context.Context, groupID int64, data []byte, name string) (string, string, error) {
				if groupID != 9 || name != file.FileName {
					t.Fatalf("unexpected destination %d, %q", groupID, name)
				}
				uploaded = data
				return "photo", "-9_1", nil
			}})

			got, _, err := svc.processMedia(t.Context(), &domain.Post{ID: 2, VKGroupID: 9, MediaCount: 1})

			info, decodeErr := jpeg.DecodeConfig(bytes.NewReader(uploaded))
			if err != nil || !slices.Equal(got, []string{"photo-9_1"}) || decodeErr != nil || info.Width != tc.wantWidth || info.Height != 700 {
				t.Fatalf("upload=%v, size=%dx%d, err=%v, decode=%v", got, info.Width, info.Height, err, decodeErr)
			}
			if !bytes.Equal(file.Data, source) || bytes.Equal(uploaded, source) != (tc.sum <= 14000) {
				t.Fatal("original or passthrough bytes changed, or oversized JPEG was left intact")
			}
		})
	}
}

func TestUploadPhotoRejectsTruncatedImageBeforeVK(t *testing.T) {
	source := testPhotoJPEG(t, 12, 12)
	file := &telegram.DownloadedFile{Type: domain.MediaTypeDocument, FileName: "broken.jpg", Data: source[:len(source)-2]}
	svc := postMediaService(file, &MockVKClient{UploadPhotoFunc: func(context.Context, int64, []byte, string) (string, string, error) {
		t.Error("VK received a truncated JPEG")
		return "photo", "-9_1", nil
	}})

	got, _, err := svc.processMedia(t.Context(), &domain.Post{ID: 2, VKGroupID: 9, MediaCount: 1})

	if !errors.Is(err, errInvalidPhoto) || len(got) != 0 {
		t.Fatalf("повреждённое фото: вложения %v, ошибка %v", got, err)
	}
}

func jpegTestSegment(marker byte, payload []byte) []byte {
	segment := []byte{0xff, marker, 0, 0}
	binary.BigEndian.PutUint16(segment[2:], uint16(len(payload)+2))
	return append(segment, payload...)
}

func testPhotoEXIF(orientation int, order binary.ByteOrder) []byte {
	tiff := make([]byte, 26)
	copy(tiff, "MM")
	if order == binary.LittleEndian {
		copy(tiff, "II")
	}
	order.PutUint16(tiff[2:], 42)
	order.PutUint32(tiff[4:], 8)
	order.PutUint16(tiff[8:], 1)
	order.PutUint16(tiff[10:], 0x112)
	order.PutUint16(tiff[12:], 3)
	order.PutUint32(tiff[14:], 1)
	order.PutUint16(tiff[18:], uint16(orientation))
	return tiff
}

func TestPhotoEXIFOrientations(t *testing.T) {
	stored := image.NewGray(image.Rect(0, 0, 3, 2))
	copy(stored.Pix, []byte{1, 2, 3, 4, 5, 6})
	for i, want := range [][]byte{
		{1, 2, 3, 4, 5, 6}, {3, 2, 1, 6, 5, 4},
		{6, 5, 4, 3, 2, 1}, {4, 5, 6, 1, 2, 3},
		{1, 4, 2, 5, 3, 6}, {4, 1, 5, 2, 6, 3},
		{6, 3, 5, 2, 4, 1}, {3, 6, 2, 5, 1, 4},
	} {
		t.Run(fmt.Sprint(i+1), func(t *testing.T) {
			for _, order := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
				exif := testPhotoEXIF(i+1, order)

				orientation, err := exifOrientation(exif)
				if err != nil {
					t.Fatal(err)
				}
				output := photoResizeTarget(stored, orientation, 3, 2, 4).(*image.Gray)
				err = resizePhoto(t.Context(), stored, output, orientation)

				wantSize := image.Pt(3, 2)
				if i >= 4 {
					wantSize = image.Pt(2, 3)
				}
				if err != nil || output.Bounds().Size() != wantSize || !bytes.Equal(output.Pix, want) {
					t.Fatalf("orientation=%d size=%v pixels=%v err=%v", orientation, output.Bounds().Size(), output.Pix, err)
				}
			}
		})
	}
}

func TestPostPhotoTG145DimensionsOrientationAndRetry(t *testing.T) {
	// Синтетический растр SDR с геометрией и структурой метаданных исходника.
	var base bytes.Buffer
	raster := image.NewYCbCr(image.Rect(0, 0, 8160, 6120), image.YCbCrSubsampleRatio420)
	if err := jpeg.Encode(&base, raster, nil); err != nil {
		t.Fatal(err)
	}
	profile := make([]byte, 132)
	binary.BigEndian.PutUint32(profile, uint32(len(profile)))
	copy(profile[16:], "RGB ")
	copy(profile[20:], "XYZ ")
	copy(profile[36:], "acsp")
	icc := jpegTestSegment(0xe2, append([]byte("ICC_PROFILE\x00\x01\x01"), profile...))
	exif := jpegTestSegment(0xe1, append([]byte("Exif\x00\x00"), testPhotoEXIF(6, binary.LittleEndian)...))
	mpf := jpegTestSegment(0xe2, []byte("MPF\x00gain-map fixture"))
	xmp := jpegTestSegment(0xe1, []byte("http://ns.adobe.com/xap/1.0/\x00hdrgm:Version"))
	source := slices.Concat(base.Bytes()[:2], exif, icc, mpf, xmp, base.Bytes()[2:], []byte("Samsung SEF fixture"))
	hash := sha256.Sum256(source)
	file := &telegram.DownloadedFile{Type: domain.MediaTypeDocument, FileName: "fixture_photo.jpg", Data: source}
	state := &retryPostMedia{postMediaState{media: domain.Media{ID: 80, TelegramMessageID: 145, TelegramFileType: domain.MediaTypeDocument}}}
	downloads, uploads := 0, 0
	var sent []byte
	tg := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
		downloads++
		return file, nil
	}}
	client := &MockVKClient{UploadPhotoFunc: func(_ context.Context, _ int64, data []byte, name string) (string, string, error) {
		uploads++
		if name != file.FileName {
			t.Fatalf("filename %q", name)
		}
		if uploads == 1 {
			sent = data
			return "", "", vk.ErrUploadBeforeSave
		}
		if len(data) == 0 || &data[0] != &sent[0] {
			t.Fatal("retry did not reuse the prepared buffer")
		}
		return "photo", "-9_1", nil
	}}
	post := &domain.Post{ID: 30, VKGroupID: 9, MediaCount: 1}
	svc := MigrationService{vkClient: client, tgClient: tg, mediaRepo: state, log: nopLogger{}, cfg: &config.Config{RetryMaxAttempts: 2}}

	got, _, err := svc.processMedia(t.Context(), post)
	resumed, _, resumeErr := svc.processMedia(t.Context(), post)

	info, decodeErr := jpeg.DecodeConfig(bytes.NewReader(sent))
	metadata, metadataErr := readJPEGMetadata(sent)
	want := []string{"photo-9_1"}
	if err != nil || resumeErr != nil || !slices.Equal(got, want) || !slices.Equal(resumed, want) || state.pending || downloads != 1 || uploads != 2 {
		t.Fatalf("post=%v/%v resume=%v/%v downloads=%d uploads=%d pending=%v", got, err, resumed, resumeErr, downloads, uploads, state.pending)
	}
	if decodeErr != nil || info.Width != 6000 || info.Height != 8000 || sha256.Sum256(file.Data) != hash {
		t.Fatalf("output size=%dx%d decode=%v or the original was modified", info.Width, info.Height, decodeErr)
	}
	if metadataErr != nil || metadata.exif != nil || len(metadata.colorChunks) != 1 || !bytes.Equal(metadata.colorChunks[0], icc) ||
		bytes.Contains(sent, mpf) || bytes.Contains(sent, xmp) || bytes.Contains(sent, []byte("Samsung SEF")) {
		t.Fatalf("unexpected output metadata: EXIF=%t ICC segments=%d err=%v", metadata.exif != nil, len(metadata.colorChunks), metadataErr)
	}
}

func TestPhotoPNGResizePreservesAlphaAndColorChunks(t *testing.T) {
	input := image.NewNRGBA64(image.Rect(0, 0, 13301, 700))
	for y := 0; y < 10; y++ {
		for x := 0; x < 10; x++ {
			input.SetNRGBA64(x, y, color.NRGBA64{R: 0xf123, G: 0x4321, B: 0x1256, A: 0x8000})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, input); err != nil {
		t.Fatal(err)
	}
	chunk := func(name string, payload []byte) []byte {
		result := make([]byte, 8, 12+len(payload))
		binary.BigEndian.PutUint32(result, uint32(len(payload)))
		copy(result[4:], name)
		result = append(result, payload...)
		return binary.BigEndian.AppendUint32(result, crc32.ChecksumIEEE(result[4:]))
	}
	gamma := chunk("gAMA", binary.BigEndian.AppendUint32(nil, 45455))
	exif := chunk("eXIf", testPhotoEXIF(8, binary.BigEndian))
	source := slices.Concat(encoded.Bytes()[:33], gamma, exif, encoded.Bytes()[33:])

	resized, err := prepareVKPhoto(t.Context(), source)

	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(resized))
	if err != nil {
		t.Fatal(err)
	}
	result, ok := img.(*image.NRGBA64)
	if !ok || img.Bounds().Size() != image.Pt(700, 13300) || !bytes.Contains(resized, gamma) || bytes.Contains(resized, exif) {
		t.Fatalf("invalid PNG output: %T %v", img, img.Bounds())
	}
	if pixel := result.NRGBA64At(0, 13299); pixel.A != 0x8000 || pixel.R < 0xf120 || pixel.R > 0xf126 || pixel.G < 0x431e || pixel.G > 0x4324 {
		t.Fatalf("partially transparent color changed: %#v", pixel)
	}
	if pixel := result.NRGBA64At(699, 0); pixel.A != 0 {
		t.Fatalf("transparent pixel became opaque: %#v", pixel)
	}
}

func TestPhotoDecodeLimitsAndCancellation(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	withSize := func(w, h uint32) []byte {
		data := bytes.Clone(encoded.Bytes())
		binary.BigEndian.PutUint32(data[16:20], w)
		binary.BigEndian.PutUint32(data[20:24], h)
		binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
		return data
	}
	for _, tc := range []struct {
		w, h uint32
		want string
	}{
		{8000, 8000, "unsafe photo dimensions"},
		{2100, 99, "aspect ratio"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			source := withSize(tc.w, tc.h)

			out, err := prepareVKPhoto(t.Context(), source)

			if out != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("output size=%d err=%v", len(out), err)
			}
		})
	}

	t.Run("oversized PNG document", func(t *testing.T) {
		file := &telegram.DownloadedFile{Type: domain.MediaTypeDocument, Data: withSize(8000, 8000)}

		got, err := prepareUploadPhoto(t.Context(), file)

		if err != nil || got != file {
			t.Fatalf("ожидался исходный документ, ошибка %v", err)
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := prepareVKPhoto(ctx, encoded.Bytes())
	if out != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("output size=%d err=%v", len(out), err)
	}
}

func oversizedJPEG(t *testing.T) []byte {
	t.Helper()
	data := testPhotoJPEG(t, 8, 8)
	i := bytes.Index(data, []byte{0xff, 0xc0})
	if i < 0 {
		t.Fatal("нет заголовка кадра JPEG")
	}
	binary.BigEndian.PutUint16(data[i+5:], 12240)
	binary.BigEndian.PutUint16(data[i+7:], 16320)

	return data
}

func TestOversizedJPEGCommentResume(t *testing.T) {
	for _, unresolved := range []bool{false, true} {
		t.Run(fmt.Sprintf("unresolved=%t", unresolved), func(t *testing.T) {
			source := append(oversizedJPEG(t), []byte("SEFHmetadataSEFT")...)
			state := &commentMediaState{receipts: map[string]string{"11:0": "doc-9_1"}}
			downloads, uploads := 0, 0
			tg := retryCommentDownloader{&MockTGClient{DownloadMediaFunc: func(_ context.Context, _ int64, id, _ int, _ int64) (*telegram.DownloadedFile, error) {
				downloads++
				if id != 12 {
					t.Fatalf("повторное скачивание %d", id)
				}
				return &telegram.DownloadedFile{Type: domain.MediaTypeDocument, FileName: "original.jpg", Data: bytes.Clone(source)}, nil
			}}}
			client := &MockVKClient{UploadDocumentFunc: func(_ context.Context, group int64, data []byte, name string) (string, string, error) {
				uploads++
				if group != 9 || name != "original.jpg" || !bytes.Equal(data, source) {
					t.Fatal("изменились группа, имя или байты документа")
				}
				if unresolved {
					return "", "", vk.ErrDocumentSaveUnresolved
				}
				return "doc", "-9_2", nil
			}}
			comment := &domain.Comment{ID: 1, TelegramMessageID: 11, TelegramAlbumIDs: []int{11, 12}, TelegramMediaThreadID: 3}
			run := func() ([]string, error) {
				svc := &MigrationService{tgClient: tg, vkClient: client, cfg: &config.Config{RetryMaxAttempts: 2}, log: nopLogger{}}
				return svc.commentAttachments(t.Context(), state, &domain.Post{VKGroupID: 9}, comment)
			}

			first, err := run()
			second, retryErr := run()

			if downloads != 1 || uploads != 1 {
				t.Fatalf("скачиваний %d, загрузок %d, ошибки %v / %v", downloads, uploads, err, retryErr)
			}
			if unresolved {
				if !errors.Is(err, vk.ErrDocumentSaveUnresolved) || !errors.Is(err, repository.ErrVKUploadPending) || !errors.Is(retryErr, repository.ErrVKUploadPending) {
					t.Fatalf("потеряно резервирование: %v / %v, %v", err, retryErr, state.receipts)
				}
			} else if err != nil || retryErr != nil || !slices.Equal(first, []string{"doc-9_1", "doc-9_2"}) || !slices.Equal(first, second) {
				t.Fatalf("вложения %v / %v, ошибки %v / %v", first, second, err, retryErr)
			}
		})
	}
}

func TestOversizedJPEGRejectsPhotoAndTruncatedDocument(t *testing.T) {
	data := oversizedJPEG(t)
	truncated := data[: len(data)-2 : len(data)-2]
	for _, file := range []*telegram.DownloadedFile{
		{Type: domain.MediaTypePhoto, Data: data},
		{Type: domain.MediaTypeDocument, Data: truncated},
		{Type: domain.MediaTypeDocument, Data: append(truncated, jpegTestSegment(0xfe, []byte{0xff, 0xd9})...)},
		{Type: domain.MediaTypeDocument, Data: append(truncated, 0xff, 0x00, 0xd9)},
		{Type: domain.MediaTypeDocument, Data: append(truncated, 0xff, 0xe1, 0, 10, 0xff, 0xd9)},
	} {
		got, err := prepareUploadPhoto(t.Context(), file)

		if got != nil || !errors.Is(err, errInvalidPhoto) {
			t.Fatalf("тип %s, ошибка %v", file.Type, err)
		}
	}
}

func TestOversizedJPEGDocumentEnd(t *testing.T) {
	data := oversizedJPEG(t)
	scan := data[: len(data)-2 : len(data)-2]
	second := append(scan, jpegTestSegment(0xfe, []byte{0xff, 0xd9})...)
	second = append(second, data[bytes.Index(data, []byte{0xff, 0xda}):]...)
	for _, source := range [][]byte{
		data,
		second,
		append(data, []byte("SEFHmetadataSEFT")...),
		append(scan, 0xff, 0x00, 0xd9, 0xff, 0xd0, 1, 0xff, 0xff, 0xd9),
	} {
		file := &telegram.DownloadedFile{Type: domain.MediaTypeDocument, Data: source}

		got, err := prepareUploadPhoto(t.Context(), file)

		if err != nil || got != file {
			t.Fatalf("ожидался исходный документ, длина %d, ошибка %v", len(source), err)
		}
	}
}
