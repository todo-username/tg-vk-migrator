package vk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/object"
	"github.com/telegram-vk-migrator/internal/domain"
)

const (
	maxPhotoBytes       = 20 << 20
	fullSizeMinLongEdge = 1024
)

var photoAccessKey = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)

type commentPhotoReceiptsKey struct{}

func WithCommentPhotoReceipts(ctx context.Context, receipts map[string]domain.CommentPhotoReceipt) context.Context {
	if len(receipts) == 0 {
		return ctx
	}

	return context.WithValue(ctx, commentPhotoReceiptsKey{}, receipts)
}

func commentPhotoReceipts(ctx context.Context) map[string]domain.CommentPhotoReceipt {
	receipts, _ := ctx.Value(commentPhotoReceiptsKey{}).(map[string]domain.CommentPhotoReceipt)

	return receipts
}

func keyedCommentPhotos(ctx context.Context, attachments []string) []string {
	receipts := commentPhotoReceipts(ctx)
	if len(receipts) == 0 {
		return attachments
	}

	keyed := slices.Clone(attachments)
	for i, attachment := range keyed {
		if key := receipts[attachment].AccessKey; photoAccessKey.MatchString(key) {
			keyed[i] += "_" + key
		}
	}

	return keyed
}

func (c *Client) UploadCommentPhoto(ctx context.Context, groupID int64, data []byte, name string) (string, string, domain.CommentPhotoReceipt, error) {
	photo, err := c.savePhoto(ctx, groupID, data, name)
	if err != nil {
		return "", "", domain.CommentPhotoReceipt{}, err
	}

	// Загрузка уже прошла. Сбой необязательной проверки CDN, включая отмену, не должен вести к её повтору.
	evidenceCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	receipt := domain.CommentPhotoReceipt{
		AccessKey:     photo.AccessKey,
		Upload:        photoFingerprint(evidenceCtx, data, 0, 0),
		WhiteRasterV1: smallWhitePhotoRaster(evidenceCtx, data),
	}

	if receipt.Upload.RasterV2 != "" {
		receipt.UploadWidth, receipt.UploadHeight = commentPhotoDimensions(data)
	}

	renditions := fullSizeRenditions(photo)
	small := exactSmallPhotoRenditions(photo, receipt.UploadWidth, receipt.UploadHeight)
	if len(renditions) == 0 && len(small) == 0 {
		if fetched, ok := c.lookupCommentPhoto(evidenceCtx, photo.ToAttachment(), receipt.AccessKey); ok {
			if receipt.AccessKey == "" {
				receipt.AccessKey = fetched.AccessKey
			}

			renditions = fullSizeRenditions(fetched)
			small = exactSmallPhotoRenditions(fetched, receipt.UploadWidth, receipt.UploadHeight)
		}
	}

	receipt.FullSize = c.photoFingerprints(evidenceCtx, renditions)
	receipt.SmallFullSize = c.photoFingerprints(evidenceCtx, small)

	return "photo", strings.TrimPrefix(photo.ToAttachment(), "photo"), receipt, nil
}

func (c *Client) lookupCommentPhoto(ctx context.Context, id, key string) (object.PhotosPhoto, bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	param := strings.TrimPrefix(id, "photo")
	if photoAccessKey.MatchString(key) {
		param += "_" + key
	}

	photos, err := c.api.PhotosGetByID(api.Params{"photos": param, "photo_sizes": true}.WithContext(ctx))
	if err != nil || len(photos) != 1 || photos[0].ToAttachment() != id {
		return object.PhotosPhoto{}, false
	}

	return photos[0], true
}

// Для подтверждения подлинности используется заявленная версия с наибольшей площадью.
// Минимум длинной стороны исключает превью, сохраняя поддержку панорам и узких изображений с короткой стороной менее 512 пикселей.
func fullSizeRenditions(photo object.PhotosPhoto) []object.BaseImage {
	return largestPhotoRenditions(photo, fullSizeMinLongEdge)
}

func largestPhotoRenditions(photo object.PhotosPhoto, minLongEdge float64) []object.BaseImage {
	var best []object.BaseImage
	var area float64
	add := func(r object.BaseImage) {
		if r.Width <= 0 || r.Height <= 0 {
			return
		}

		size := r.Width * r.Height
		if size > area {
			area = size
			best = best[:0]
		}

		if size == area && max(r.Width, r.Height) >= minLongEdge && r.URL != "" && len(best) < 2 &&
			!slices.ContainsFunc(best, func(b object.BaseImage) bool { return b.URL == r.URL }) {
			best = append(best, r)
		}
	}
	for _, size := range photo.Sizes {
		add(size.BaseImage)
	}

	for _, image := range photo.Images {
		add(image.BaseImage)
	}

	return best
}

func commentPhotoDimensions(data []byte) (int, int) {
	info, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}

	return info.Width, info.Height
}

// exactSmallPhotoRenditions исключает превью по обеим сторонам исходной загрузки.
func exactSmallPhotoRenditions(photo object.PhotosPhoto, width, height int) []object.BaseImage {
	if width <= 0 || height <= 0 || max(width, height) >= fullSizeMinLongEdge {
		return nil
	}

	renditions := largestPhotoRenditions(photo, 0)

	return slices.DeleteFunc(renditions, func(r object.BaseImage) bool {
		return r.Width != float64(width) || r.Height != float64(height)
	})
}

func (c *Client) photoFingerprints(ctx context.Context, renditions []object.BaseImage) []domain.PhotoFingerprint {
	var fingerprints []domain.PhotoFingerprint
	for _, rendition := range renditions {
		if ctx.Err() != nil {
			break
		}

		fingerprint, err := c.downloadPhotoFingerprint(ctx, rendition)
		if err == nil && !slices.Contains(fingerprints, fingerprint) {
			fingerprints = append(fingerprints, fingerprint)
		}
	}

	return fingerprints
}

func fingerprintsMatch(a, b []domain.PhotoFingerprint) bool {
	for _, x := range a {
		for _, y := range b {
			if x.FileSHA256 != "" && x.FileSHA256 == y.FileSHA256 || x.RasterV2 != "" && x.RasterV2 == y.RasterV2 {
				return true
			}
		}
	}

	return false
}

// verifyCommentPhotoCopies сверяет только позиции, в которых сменился ID вложения.
// Остальные позиции подтверждаются по точным ID.
func (c *Client) verifyCommentPhotoCopies(ctx context.Context, item object.WallWallComment, expected []string, positions []int, photos []object.PhotosPhoto) error {
	return c.verifyPhotoCopies(ctx, "vk_comment_id", item.ID, expected, positions, photos)
}

// Для стены и комментария используем одинаковые доказательства содержимого опубликованной копии.
func (c *Client) verifyPhotoCopies(ctx context.Context, field string, recordID int, expected []string, positions []int, photos []object.PhotosPhoto) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	refs := make([][]domain.PhotoFingerprint, len(positions))
	uploads := make([][]domain.PhotoFingerprint, len(positions))
	smallRefs := make([][]domain.PhotoFingerprint, len(positions))
	sizes := make([]image.Point, len(positions))
	receipts := commentPhotoReceipts(ctx)
	sourceData := trustedCommentPhotoSources(ctx, receipts)

	for i, pos := range positions {
		id := commentAttachmentIdentity(expected[pos])
		receipt := receipts[id]
		uploads[i] = []domain.PhotoFingerprint{receipt.Upload}
		refs[i] = append(slices.Clone(receipt.FullSize), receipt.Upload)

		sizes[i] = image.Pt(receipt.UploadWidth, receipt.UploadHeight)
		smallRefs[i] = slices.Clone(receipt.SmallFullSize)

		if len(receipt.FullSize) == 0 && len(receipt.SmallFullSize) == 0 {
			key := receipt.AccessKey
			if key == "" {
				key = strings.TrimPrefix(expected[pos], id+"_")
				if key == id {
					key = ""
				}
			}

			if source, ok := c.lookupCommentPhoto(ctx, id, key); ok {
				renditions := fullSizeRenditions(source)
				refs[i] = append(refs[i], c.photoFingerprints(ctx, renditions)...)

				if len(renditions) == 0 && len(largestPhotoRenditions(source, 0)) > 0 {
					// Для старой квитанции размеры берём только из файла, совпавшего с отпечатком загрузки.
					if sizes[i] == (image.Point{}) {
						width, height := commentPhotoDimensions(sourceData(id))
						sizes[i] = image.Pt(width, height)
					}

					smallRefs[i] = c.photoFingerprints(ctx, exactSmallPhotoRenditions(source, sizes[i].X, sizes[i].Y))
				}
			}
		}
	}

	var whiteRasters map[string]string
	var jpegHashes map[string]string
	var checkedWhite, checkedJPEG bool
	for i, photo := range photos {
		renditions := fullSizeRenditions(photo)
		if len(renditions) == 0 {
			if fetched, ok := c.lookupCommentPhoto(ctx, photo.ToAttachment(), photo.AccessKey); ok {
				renditions = fullSizeRenditions(fetched)
				if len(renditions) > 0 || sizes[i] == (image.Point{}) || len(largestPhotoRenditions(photo, 0)) == 0 ||
					len(exactSmallPhotoRenditions(fetched, sizes[i].X, sizes[i].Y)) > 0 {
					photo = fetched
				}
			}
		}

		references := refs
		small := len(renditions) == 0
		if small {
			// Уменьшенную версию можно подтверждать по точным данным загрузки. Две копии CDN могут совпасть лишь по миниатюре.
			references = uploads
			if uploads[i][0] != (domain.PhotoFingerprint{}) {
				renditions = largestPhotoRenditions(photo, 0)
			}
		}

		actual := c.photoFingerprints(ctx, renditions)
		exactSmall := small && len(exactSmallPhotoRenditions(photo, sizes[i].X, sizes[i].Y)) > 0 &&
			fingerprintsMatch(smallRefs[i], actual)

		for j := range references {
			if j != i && (fingerprintsMatch(references[j], actual) || fingerprintsMatch(smallRefs[j], actual) ||
				exactSmall && fingerprintsMatch(refs[j], actual)) {
				return fmt.Errorf("%w: record %d has ambiguous photo evidence at position %d", ErrCommentPhotoUnverified, recordID, positions[i]+1)
			}
		}

		if !exactSmall && !fingerprintsMatch(references[i], actual) {
			id := commentAttachmentIdentity(expected[positions[i]])
			if small && len(actual) > 0 && ctx.Err() == nil {
				if !checkedWhite {
					whiteRasters = commentPhotoWhiteRasters(ctx, receipts, expected, sourceData)
					checkedWhite = true
				}

				if exactWhiteCopy(whiteRasters, receipts, id, actual) {
					continue
				}

				if !checkedJPEG {
					jpegHashes = commentPhotoJPEGHashes(ctx, receipts, expected, sourceData)
					checkedJPEG = true
				}

				if exactCommentJPEGCopy(jpegHashes, whiteRasters, refs, uploads, i, id, actual) {
					continue
				}
			}

			return fmt.Errorf("%w: record %d has unexpected attachments or no exact photo evidence at position %d",
				ErrCommentPhotoUnverified, recordID, positions[i]+1)
		}
	}

	for i, photo := range photos {
		c.log.Info("VK photo copy verified", field, recordID,
			"source_photo", commentAttachmentIdentity(expected[positions[i]]), "published_photo", photo.ToAttachment())
	}

	return nil
}

func (c *Client) downloadPhotoFingerprint(ctx context.Context, rendition object.BaseImage) (domain.PhotoFingerprint, error) {
	var empty domain.PhotoFingerprint
	imageURL, err := url.Parse(rendition.URL)
	if err != nil || imageURL.Scheme != "https" || imageURL.User != nil || imageURL.Port() != "" ||
		!isVKCommentPhotoHost(imageURL.Hostname()) {
		return empty, errors.New("unrecognized VK photo CDN URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL.String(), nil)
	if err != nil {
		return empty, errors.New("invalid VK photo CDN request")
	}

	req.Header.Set("Accept", "image/jpeg, image/png")
	client := *c.httpClient
	client.Jar = nil
	client.Timeout = 2500 * time.Millisecond
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := client.Do(req)
	if err != nil {
		return empty, uploadTransportError(err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return empty, fmt.Errorf("VK photo CDN returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPhotoBytes+1))
	if err != nil {
		return empty, errors.New("could not read VK photo CDN response")
	}

	if len(body) > maxPhotoBytes {
		return empty, errors.New("VK photo rendition exceeds size limit")
	}

	fingerprint := photoFingerprint(ctx, body, rendition.Width, rendition.Height)
	if fingerprint.RasterV2 == "" {
		return empty, errors.New("VK photo CDN response is not a complete supported image")
	}

	return fingerprint, nil
}

func photoFingerprint(ctx context.Context, data []byte, width, height float64) domain.PhotoFingerprint {
	fingerprint := domain.PhotoFingerprint{FileSHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	if len(data) > maxPhotoBytes || ctx.Err() != nil {
		return fingerprint
	}

	info, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || info.Width <= 0 || info.Height <= 0 || info.Width > 25_000_000/info.Height ||
		width > 0 && float64(info.Width) != width || height > 0 && float64(info.Height) != height {
		return fingerprint
	}

	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return fingerprint
	}

	fingerprint.RasterV2 = photoRasterSHA256(ctx, img, info.Width, info.Height)

	return fingerprint
}

func photoRasterSHA256(ctx context.Context, img image.Image, width, height int) string {
	bounds := img.Bounds()
	hash := sha256.New()
	var dimensions [8]byte
	binary.BigEndian.PutUint32(dimensions[:4], uint32(width))
	binary.BigEndian.PutUint32(dimensions[4:], uint32(height))
	hash.Write(dimensions[:])
	row := make([]byte, width*8)

	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if ctx.Err() != nil {
			return ""
		}

		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			rgba := straightRGBA16(img.At(x, y))
			pixel := row[(x-bounds.Min.X)*8:]
			binary.BigEndian.PutUint16(pixel, rgba.R)
			binary.BigEndian.PutUint16(pixel[2:], rgba.G)
			binary.BigEndian.PutUint16(pixel[4:], rgba.B)
			binary.BigEndian.PutUint16(pixel[6:], rgba.A)
		}

		hash.Write(row)
	}

	return fmt.Sprintf("%x", hash.Sum(nil))
}

func straightRGBA16(pixel color.Color) color.NRGBA64 {
	switch p := pixel.(type) {
	case color.NRGBA64:
		return p
	case color.NRGBA:
		return color.NRGBA64{R: uint16(p.R) * 257, G: uint16(p.G) * 257, B: uint16(p.B) * 257, A: uint16(p.A) * 257}
	default:
		return color.NRGBA64Model.Convert(pixel).(color.NRGBA64)
	}
}

func isVKCommentPhotoHost(host string) bool {
	host = strings.ToLower(host)

	return strings.HasSuffix(host, ".userapi.com") || strings.HasSuffix(host, ".vkuserphoto.ru")
}
