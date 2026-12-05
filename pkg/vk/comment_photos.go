package vk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/SevereCloud/vksdk/v3/object"
)

// verifyCommentPhotoCopies handles community comments whose photos VK copied
// into its comment album. A new ID is accepted only after comparing content.
func (c *Client) verifyCommentPhotoCopies(ctx context.Context, groupID int64, item object.WallWallComment, expected []string) (bool, error) {
	if int64(item.FromID) != -groupID || len(item.Attachments) < len(expected) {
		return false, nil
	}

	type photoPair struct{ source, copy string }
	var pairs []photoPair
	var photoIDs []string
	seen := make(map[string]bool, len(item.Attachments))
	i := 0
	for _, attachment := range item.Attachments {
		if isCommentLinkPreview(item, attachment) {
			continue
		}
		actual := visibleCommentAttachment(attachment)
		if i >= len(expected) || actual == "" || seen[actual] {
			return false, nil
		}
		seen[actual] = true
		source := expected[i]
		i++
		if commentAttachmentIdentity(source) == actual {
			continue
		}
		if !strings.HasPrefix(source, "photo") || attachment.Type != "photo" ||
			int64(attachment.Photo.OwnerID) != -groupID || attachment.Photo.AlbumID != -8 || attachment.Photo.ID <= 0 {
			return false, nil
		}
		pairs = append(pairs, photoPair{commentAttachmentIdentity(source), actual})
		photoIDs = append(photoIDs, strings.TrimPrefix(source, "photo"), strings.TrimPrefix(actual, "photo"))
	}
	if i != len(expected) || len(pairs) == 0 {
		return false, nil
	}

	photos, err := c.api.PhotosGetByID(api.Params{"photos": photoIDs, "photo_sizes": true}.WithContext(ctx))
	if err != nil {
		return false, fmt.Errorf("read photo identities for comment %d: %w", item.ID, err)
	}
	byID := make(map[string]object.PhotosPhoto, len(photos))
	for _, photo := range photos {
		id := photo.ToAttachment()
		if _, exists := byID[id]; exists {
			return false, nil
		}
		byID[id] = photo
	}

	for _, pair := range pairs {
		source := largestPhotoRendition(byID[pair.source])
		copied := largestPhotoRendition(byID[pair.copy])
		if source.URL == "" || copied.URL == "" || source.Width != copied.Width || source.Height != copied.Height {
			return false, nil
		}
		sourceHash, err := c.commentPhotoDigest(ctx, source)
		if err != nil {
			return false, fmt.Errorf("read source %s: %w", pair.source, err)
		}
		copyHash, err := c.commentPhotoDigest(ctx, copied)
		if err != nil {
			return false, fmt.Errorf("read published %s: %w", pair.copy, err)
		}
		if sourceHash != copyHash {
			return false, nil
		}
	}
	for _, pair := range pairs {
		c.log.Info("VK comment photo copy verified", "vk_comment_id", item.ID, "source_photo", pair.source, "published_photo", pair.copy)
	}
	return true, nil
}

func largestPhotoRendition(photo object.PhotosPhoto) object.BaseImage {
	var largest object.BaseImage
	for _, size := range photo.Sizes {
		if size.Width > 0 && size.Height > 0 && size.Width*size.Height > largest.Width*largest.Height {
			largest = size.BaseImage
		}
	}
	for _, image := range photo.Images {
		if image.Width > 0 && image.Height > 0 && image.Width*image.Height > largest.Width*largest.Height {
			largest = image.BaseImage
		}
	}
	return largest
}

func (c *Client) commentPhotoDigest(ctx context.Context, rendition object.BaseImage) ([sha256.Size]byte, error) {
	const (
		maxBytes  = 20 << 20
		maxPixels = 25_000_000
	)
	var empty [sha256.Size]byte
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
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return empty, errors.New("could not read VK photo CDN response")
	}
	if len(body) > maxBytes {
		return empty, errors.New("VK photo rendition exceeds size limit")
	}
	info, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil || float64(info.Width) != rendition.Width || float64(info.Height) != rendition.Height {
		return empty, errors.New("VK photo CDN response is not a supported image with the requested dimensions")
	}
	// Decode the whole rendition so a shared truncated prefix cannot establish identity.
	if info.Width <= 0 || info.Height <= 0 || info.Width > maxPixels/info.Height {
		return empty, errors.New("VK photo rendition exceeds pixel limit")
	}
	if _, _, err := image.Decode(bytes.NewReader(body)); err != nil {
		return empty, errors.New("could not decode the complete VK photo rendition")
	}
	return sha256.Sum256(body), nil
}

func isVKCommentPhotoHost(host string) bool {
	host = strings.ToLower(host)
	return strings.HasSuffix(host, ".userapi.com") || strings.HasSuffix(host, ".vkuserphoto.ru")
}
