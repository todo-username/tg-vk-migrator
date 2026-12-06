package vk

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/telegram-vk-migrator/pkg/ratelimiter"

	"github.com/SevereCloud/vksdk/v3/object"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/logger"
)

func TestPhotoFingerprintDistinguishesTransparentPNGColors(t *testing.T) {
	fingerprint := func(r uint16, alpha uint16, compression png.CompressionLevel) domain.PhotoFingerprint {
		t.Helper()
		img := image.NewNRGBA64(image.Rect(0, 0, 1, 1))
		img.SetNRGBA64(0, 0, color.NRGBA64{R: r, A: alpha})
		var out bytes.Buffer
		encoder := png.Encoder{CompressionLevel: compression}
		if err := encoder.Encode(&out, img); err != nil {
			t.Fatal(err)
		}
		return photoFingerprint(t.Context(), out.Bytes(), 0, 0)
	}
	for _, alpha := range []uint16{0, 1} {
		a := fingerprint(1, alpha, png.NoCompression)
		b := fingerprint(2, alpha, png.NoCompression)
		c := fingerprint(1, alpha, png.BestCompression)
		if a.FileSHA256 == c.FileSHA256 || !fingerprintsMatch([]domain.PhotoFingerprint{a}, []domain.PhotoFingerprint{c}) {
			t.Fatalf("re-encoded PNG did not match at alpha %d", alpha)
		}
		if fingerprintsMatch([]domain.PhotoFingerprint{a}, []domain.PhotoFingerprint{b}) {
			t.Fatalf("distinct straight RGB samples matched at alpha %d", alpha)
		}
	}
}

func TestPhotoReceiptV1DoesNotProvideFullSizeEvidence(t *testing.T) {
	var receipt domain.CommentPhotoReceipt
	if err := json.Unmarshal([]byte(`{"access_key":"legacy_key","upload":{"file_sha256":"original","rgba16_sha256_v1":"old"},
		"renditions":[{"file_sha256":"thumbnail","rgba16_sha256_v1":"old"}]}`), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.AccessKey != "legacy_key" || receipt.Upload.FileSHA256 != "original" {
		t.Fatal("legacy upload SHA-256 or access key was lost")
	}
	candidate := []domain.PhotoFingerprint{{FileSHA256: "thumbnail", RasterV2: "old"}}
	if len(receipt.FullSize) != 0 || fingerprintsMatch([]domain.PhotoFingerprint{receipt.Upload}, candidate) {
		t.Fatal("unversioned rendition or old raster became v2 evidence")
	}
}

func TestPhotoCopyVerificationBoundsRequestsForTwoPhotos(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var assets [2][]byte
		receipts := make(map[string]domain.CommentPhotoReceipt)
		var photos []object.PhotosPhoto
		expected := []string{"photo7_17", "photo7_18"}
		for i, source := range expected {
			img := image.NewRGBA(image.Rect(0, 0, 1024, 512))
			img.SetRGBA(0, 0, color.RGBA{R: uint8(i + 1), A: 255})
			var data bytes.Buffer
			if err := png.Encode(&data, img); err != nil {
				t.Fatal(err)
			}
			assets[i] = data.Bytes()
			receipts[source] = domain.CommentPhotoReceipt{FullSize: []domain.PhotoFingerprint{photoFingerprint(t.Context(), data.Bytes(), 0, 0)}}
			var photo object.PhotosPhoto
			photo.ID, photo.OwnerID = 30+i, -9
			for j := 0; j < 24; j++ {
				width, height := 256, 128
				if j >= 22 {
					width, height = 1024, 512
				}
				photo.Sizes = append(photo.Sizes, object.PhotosPhotoSizes{BaseImage: object.BaseImage{
					Width: float64(width), Height: float64(height),
					URL: fmt.Sprintf("https://cdn.userapi.com/%d/%d", i, j),
				}})
			}
			photos = append(photos, photo)
		}
		calls := 0
		client := &Client{log: logger.NewLogger(), httpClient: &http.Client{Transport: photoTestTransport(func(req *http.Request) (*http.Response, error) {
			var photo, index int
			if _, err := fmt.Sscanf(req.URL.Path, "/%d/%d", &photo, &index); err != nil || index < 22 {
				t.Fatalf("unexpected CDN request %s", req.URL.Path)
			}
			calls++
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-time.After(2400 * time.Millisecond):
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(assets[photo]))}, nil
			}
		})}}
		start := time.Now()
		ctx := WithCommentPhotoReceipts(t.Context(), receipts)
		err := client.verifyCommentPhotoCopies(ctx, object.WallWallComment{ID: 1}, expected, []int{0, 1}, photos)
		if err != nil || calls != 4 || time.Since(start) != 9600*time.Millisecond {
			t.Fatalf("verification=%v requests=%d elapsed=%v", err, calls, time.Since(start))
		}
	})
}

type photoTestTransport func(*http.Request) (*http.Response, error)

func (f photoTestTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestFullSizeRenditionsOnlyUsesLargestAdvertisedArea(t *testing.T) {
	portrait := object.BaseImage{Width: 264, Height: 1440, URL: "https://cdn.userapi.com/full"}
	preview := object.BaseImage{Width: 235, Height: 1280, URL: "https://cdn.userapi.com/smaller"}
	small := object.BaseImage{Width: 164, Height: 900, URL: "https://cdn.userapi.com/preview"}
	missing := object.BaseImage{Width: 288, Height: 1600}
	for _, tc := range []struct {
		name  string
		sizes []object.BaseImage
		want  string
	}{
		{name: "tall full size", sizes: []object.BaseImage{preview, portrait}, want: portrait.URL},
		{name: "largest has no URL", sizes: []object.BaseImage{portrait, missing}},
		{name: "preview only", sizes: []object.BaseImage{small}},
		{name: "invalid dimensions", sizes: []object.BaseImage{{Width: 1200, URL: portrait.URL}, {Width: -1200, Height: 512, URL: portrait.URL}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var photo object.PhotosPhoto
			for _, size := range tc.sizes {
				photo.Sizes = append(photo.Sizes, object.PhotosPhotoSizes{BaseImage: size})
			}

			got := fullSizeRenditions(photo)

			if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || got[0].URL != tc.want) {
				t.Fatalf("renditions=%v want URL %q", got, tc.want)
			}
		})
	}
}

func TestVerifySmallCommentPhotoRequiresExactUploadEvidence(t *testing.T) {
	encode := func(width int, marker uint8, compression png.CompressionLevel) []byte {
		t.Helper()
		img := image.NewRGBA(image.Rect(0, 0, width, width/2))
		img.SetRGBA(0, 0, color.RGBA{R: marker, A: 255})
		var out bytes.Buffer
		encoder := png.Encoder{CompressionLevel: compression}
		if err := encoder.Encode(&out, img); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	const source = "photo7_17"
	for _, tc := range []struct {
		name        string
		width       int
		marker      uint8
		compression png.CompressionLevel
		staleRaster bool
		want        error
	}{
		{name: "same file with different saved raster", width: 800, marker: 1, compression: png.NoCompression, staleRaster: true},
		{name: "same exact raster in a different file", width: 800, marker: 1, compression: png.BestCompression},
		{name: "shared thumbnail with no full-size variant", width: 130, marker: 1, want: ErrCommentPhotoUnverified},
		{name: "different image at original dimensions", width: 800, marker: 2, want: ErrCommentPhotoUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			upload := photoFingerprint(t.Context(), encode(800, 1, png.NoCompression), 0, 0)
			if tc.staleRaster {
				upload.RasterV2 = "different-saved-raster"
			}
			copyBytes := encode(tc.width, tc.marker, tc.compression)
			thumbnail := photoFingerprint(t.Context(), encode(130, 1, png.DefaultCompression), 0, 0)
			receipt := domain.CommentPhotoReceipt{Upload: upload, FullSize: []domain.PhotoFingerprint{thumbnail}}
			ctx := WithCommentPhotoReceipts(t.Context(), map[string]domain.CommentPhotoReceipt{source: receipt})
			limiter := ratelimiter.New(100)
			t.Cleanup(limiter.Stop)
			client := NewClient(StaticToken("fixture"), limiter, logger.NewLogger())
			transport := photoTestTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/method/photos.getById":
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(`{"response":[]}`))}, nil
				case "/candidate":
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(copyBytes))}, nil
				default:
					t.Fatalf("unexpected request %s", req.URL.Path)
					return nil, nil
				}
			})
			client.httpClient = &http.Client{Transport: transport}
			client.api.Client = client.httpClient
			var photo object.PhotosPhoto
			photo.ID, photo.OwnerID = 27, -9
			photo.Sizes = []object.PhotosPhotoSizes{{BaseImage: object.BaseImage{
				Width: float64(tc.width), Height: float64(tc.width / 2), URL: "https://cdn.userapi.com/candidate",
			}}}

			// Act
			err := client.verifyCommentPhotoCopies(ctx, object.WallWallComment{ID: 1}, []string{source}, []int{0}, []object.PhotosPhoto{photo})

			// Assert
			if !errors.Is(err, tc.want) {
				t.Fatalf("verification error = %v, want %v", err, tc.want)
			}
		})
	}
}
