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

const maxPhotoBytes = 20 << 20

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
	// The upload has succeeded. Optional CDN evidence must not turn it into
	// a retryable upload failure, even if the caller has been cancelled.
	evidenceCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	receipt := domain.CommentPhotoReceipt{
		AccessKey: photo.AccessKey,
		Upload:    photoFingerprint(evidenceCtx, data, 0, 0),
	}
	renditions := fullSizeRenditions(photo)
	if len(renditions) == 0 {
		if fetched, ok := c.lookupCommentPhoto(evidenceCtx, photo.ToAttachment(), receipt.AccessKey); ok {
			if receipt.AccessKey == "" {
				receipt.AccessKey = fetched.AccessKey
			}
			renditions = fullSizeRenditions(fetched)
		}
	}
	receipt.FullSize = c.photoFingerprints(evidenceCtx, renditions)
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

// Only the largest advertised area can establish identity. The long-edge
// minimum excludes preview-only responses while allowing panoramas and tall
// photos whose full-size rendition has a short edge below 512 pixels.
func fullSizeRenditions(photo object.PhotosPhoto) []object.BaseImage {
	return largestPhotoRenditions(photo, 1024)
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

// verifyCommentPhotoCopies compares only the positions whose attachment IDs
// changed. Exact IDs elsewhere already anchor those positions.
func (c *Client) verifyCommentPhotoCopies(ctx context.Context, item object.WallWallComment, expected []string, positions []int, photos []object.PhotosPhoto) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	refs := make([][]domain.PhotoFingerprint, len(positions))
	uploads := make([][]domain.PhotoFingerprint, len(positions))
	receipts := commentPhotoReceipts(ctx)
	for i, pos := range positions {
		id := commentAttachmentIdentity(expected[pos])
		receipt := receipts[id]
		uploads[i] = []domain.PhotoFingerprint{receipt.Upload}
		refs[i] = append(slices.Clone(receipt.FullSize), receipt.Upload)
		if len(receipt.FullSize) == 0 {
			key := receipt.AccessKey
			if key == "" {
				key = strings.TrimPrefix(expected[pos], id+"_")
				if key == id {
					key = ""
				}
			}
			if source, ok := c.lookupCommentPhoto(ctx, id, key); ok {
				refs[i] = append(refs[i], c.photoFingerprints(ctx, fullSizeRenditions(source))...)
			}
		}
	}
	for i, photo := range photos {
		renditions := fullSizeRenditions(photo)
		if len(renditions) == 0 {
			if fetched, ok := c.lookupCommentPhoto(ctx, photo.ToAttachment(), photo.AccessKey); ok {
				photo = fetched
				renditions = fullSizeRenditions(photo)
			}
		}
		references := refs
		if len(renditions) == 0 {
			// A small rendition can prove identity only against the exact
			// upload. Matching two CDN renditions could match thumbnails.
			references = uploads
			if uploads[i][0] != (domain.PhotoFingerprint{}) {
				renditions = largestPhotoRenditions(photo, 0)
			}
		}
		actual := c.photoFingerprints(ctx, renditions)
		if !fingerprintsMatch(references[i], actual) {
			return fmt.Errorf("%w: comment %d has unexpected attachments or no exact photo evidence at position %d",
				ErrCommentPhotoUnverified, item.ID, positions[i]+1)
		}
		for j := range references {
			if j != i && fingerprintsMatch(references[j], actual) {
				return fmt.Errorf("%w: comment %d has ambiguous photo evidence at position %d", ErrCommentPhotoUnverified, item.ID, positions[i]+1)
			}
		}
	}
	for i, photo := range photos {
		c.log.Info("VK comment photo copy verified", "vk_comment_id", item.ID,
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
	hash := sha256.New()
	var dimensions [8]byte
	binary.BigEndian.PutUint32(dimensions[:4], uint32(info.Width))
	binary.BigEndian.PutUint32(dimensions[4:], uint32(info.Height))
	hash.Write(dimensions[:])
	bounds := img.Bounds()
	row := make([]byte, info.Width*8)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if ctx.Err() != nil {
			return fingerprint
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
	fingerprint.RasterV2 = fmt.Sprintf("%x", hash.Sum(nil))
	return fingerprint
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
