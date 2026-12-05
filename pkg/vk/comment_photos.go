package vk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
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
	receipt := domain.CommentPhotoReceipt{
		AccessKey: photo.AccessKey,
		Upload:    photoFingerprint(data, 0, 0),
	}
	// The upload has succeeded. Optional CDN evidence must not turn it into
	// a retryable upload failure, even if the caller has been cancelled.
	evidenceCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	receipt.Renditions = c.photoFingerprints(evidenceCtx, photo, nil)
	if len(receipt.Renditions) == 0 {
		if fetched, ok := c.lookupCommentPhoto(evidenceCtx, photo.ToAttachment(), receipt.AccessKey); ok {
			if receipt.AccessKey == "" {
				receipt.AccessKey = fetched.AccessKey
			}
			receipt.Renditions = c.photoFingerprints(evidenceCtx, fetched, nil)
		}
	}
	return "photo", strings.TrimPrefix(photo.ToAttachment(), "photo"), receipt, nil
}

func (c *Client) lookupCommentPhoto(ctx context.Context, id, key string) (object.PhotosPhoto, bool) {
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

func (c *Client) photoFingerprints(ctx context.Context, photo object.PhotosPhoto, seen map[string]bool) []domain.PhotoFingerprint {
	var renditions []object.BaseImage
	for _, size := range photo.Sizes {
		renditions = append(renditions, size.BaseImage)
	}
	for _, image := range photo.Images {
		renditions = append(renditions, image.BaseImage)
	}
	slices.SortStableFunc(renditions, func(a, b object.BaseImage) int {
		switch {
		case a.Width*a.Height > b.Width*b.Height:
			return -1
		case a.Width*a.Height < b.Width*b.Height:
			return 1
		default:
			return 0
		}
	})
	if seen == nil {
		seen = make(map[string]bool)
	}
	var fingerprints []domain.PhotoFingerprint
	for _, rendition := range renditions[:min(len(renditions), 24)] {
		if ctx.Err() != nil {
			break
		}
		if rendition.URL == "" || seen[rendition.URL] {
			continue
		}
		fingerprint, err := c.downloadPhotoFingerprint(ctx, rendition)
		if err == nil {
			seen[rendition.URL] = true
			if !slices.Contains(fingerprints, fingerprint) {
				fingerprints = append(fingerprints, fingerprint)
			}
		}
	}
	return fingerprints
}

func fingerprintsMatch(a, b []domain.PhotoFingerprint) bool {
	for _, x := range a {
		for _, y := range b {
			if x.FileSHA256 != "" && x.FileSHA256 == y.FileSHA256 || x.RasterV1 != "" && x.RasterV1 == y.RasterV1 {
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
	receipts := commentPhotoReceipts(ctx)
	for i, pos := range positions {
		id := commentAttachmentIdentity(expected[pos])
		receipt := receipts[id]
		refs[i] = append(slices.Clone(receipt.Renditions), receipt.Upload)
		if len(receipt.Renditions) == 0 {
			key := receipt.AccessKey
			if key == "" {
				key = strings.TrimPrefix(expected[pos], id+"_")
				if key == id {
					key = ""
				}
			}
			if source, ok := c.lookupCommentPhoto(ctx, id, key); ok {
				refs[i] = append(refs[i], c.photoFingerprints(ctx, source, nil)...)
			}
		}
	}
	for i, photo := range photos {
		seen := make(map[string]bool)
		actual := c.photoFingerprints(ctx, photo, seen)
		if !fingerprintsMatch(refs[i], actual) {
			if fetched, ok := c.lookupCommentPhoto(ctx, photo.ToAttachment(), photo.AccessKey); ok {
				actual = append(actual, c.photoFingerprints(ctx, fetched, seen)...)
			}
		}
		if !fingerprintsMatch(refs[i], actual) {
			return fmt.Errorf("%w: comment %d has unexpected attachments or no exact photo evidence at position %d",
				ErrCommentPhotoUnverified, item.ID, positions[i]+1)
		}
		for j := range refs {
			if j != i && fingerprintsMatch(refs[j], actual) {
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
	client.Timeout = 10 * time.Second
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
	fingerprint := photoFingerprint(body, rendition.Width, rendition.Height)
	if fingerprint.RasterV1 == "" {
		return empty, errors.New("VK photo CDN response is not a complete supported image")
	}
	return fingerprint, nil
}

func photoFingerprint(data []byte, width, height float64) domain.PhotoFingerprint {
	fingerprint := domain.PhotoFingerprint{FileSHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	if len(data) > maxPhotoBytes {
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
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			pixel := row[(x-bounds.Min.X)*8:]
			binary.BigEndian.PutUint16(pixel, uint16(r))
			binary.BigEndian.PutUint16(pixel[2:], uint16(g))
			binary.BigEndian.PutUint16(pixel[4:], uint16(b))
			binary.BigEndian.PutUint16(pixel[6:], uint16(a))
		}
		hash.Write(row)
	}
	fingerprint.RasterV1 = fmt.Sprintf("%x", hash.Sum(nil))
	return fingerprint
}

func isVKCommentPhotoHost(host string) bool {
	host = strings.ToLower(host)
	return strings.HasSuffix(host, ".userapi.com") || strings.HasSuffix(host, ".vkuserphoto.ru")
}
