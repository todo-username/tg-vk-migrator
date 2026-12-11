package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestMediaConversions(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}
	scratch := t.TempDir()
	t.Setenv("FFMPEG_TEMP_DIR", scratch)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	webp, err := base64.StdEncoding.DecodeString("UklGRjwAAABXRUJQVlA4IDAAAADQAQCdASoQABAAAgA0JaACdLoB+AADsAD+8Oj3/yC5YXXI1/8gP+QH/ID/+PIAAAA=")
	if err != nil {
		t.Fatal(err)
	}
	image, err := webPAsPNG(ctx, webp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(bytes.NewReader(image)); err != nil {
		t.Fatalf("стикер не преобразовался в PNG: %v", err)
	}

	voice, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=d=0.3", "-c:a", "libopus", "-f", "ogg", "pipe:1").Output()
	if err != nil {
		t.Fatalf("не удалось создать Ogg/Opus для теста: %v", err)
	}
	video, err := audioAsVideo(ctx, &telegram.DownloadedFile{Data: voice, Audio: telegram.AudioMetadata{Voice: true}})
	if err != nil {
		t.Fatal(err)
	}
	photoStory, err := prepareStoryMedia(ctx, false, image)
	if err != nil {
		t.Fatal(err)
	}
	photo, err := jpeg.DecodeConfig(bytes.NewReader(photoStory))
	if err != nil || photo.Width != 720 || photo.Height != 1280 {
		t.Fatalf("ожидалась JPEG-сторис 720 × 1280: %+v, %v", photo, err)
	}
	videoStory, err := prepareStoryMedia(ctx, true, video)
	if err != nil {
		t.Fatal(err)
	}
	check := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-i", "pipe:0",
		"-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-")
	check.Stdin = bytes.NewReader(videoStory)
	if logs, err := check.CombinedOutput(); err != nil {
		t.Fatalf("MP4 должен содержать видео и звук: %v: %s", err, logs)
	}
	animation, err := animationAsGIF(ctx, video, false)
	if err != nil {
		t.Fatal(err)
	}
	frames, err := gif.DecodeAll(bytes.NewReader(animation))
	if err != nil || len(frames.Image) < 2 {
		t.Fatalf("ожидался GIF из нескольких кадров: %v", err)
	}
	wallVideo, err := animationAsMP4(ctx, animation)
	if err != nil {
		t.Fatal(err)
	}
	if kind := http.DetectContentType(wallVideo); kind != "video/mp4" {
		t.Fatalf("ожидался MP4 для публикации на стене, получено %s", kind)
	}

	webm, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=black@0:s=64x64:r=15:d=0.3,format=yuva420p", "-c:v", "libvpx-vp9", "-f", "webm", "pipe:1").Output()
	if err != nil {
		t.Fatalf("create WebM sticker: %v", err)
	}
	stickerGIF, err := animationAsGIF(ctx, webm, true)
	if err != nil {
		t.Fatal(err)
	}
	stickerFrames, err := gif.DecodeAll(bytes.NewReader(stickerGIF))
	if err != nil || len(stickerFrames.Image) < 2 {
		t.Fatalf("WebM sticker should produce a GIF with multiple frames: %v", err)
	}
	if _, _, _, alpha := stickerFrames.Image[0].At(0, 0).RGBA(); alpha != 0 {
		t.Fatalf("WebM sticker background should be transparent, alpha = %d", alpha)
	}

	entries, err := os.ReadDir(scratch)
	if err != nil || len(entries) != 0 {
		t.Fatalf("FFmpeg scratch directory after conversion: %v, %v", entries, err)
	}
	if _, err := webPAsPNG(ctx, []byte("invalid WebP")); err == nil {
		t.Fatal("expected invalid WebP to fail conversion")
	}
	entries, err = os.ReadDir(scratch)
	if err != nil || len(entries) != 0 {
		t.Fatalf("FFmpeg scratch directory after failed conversion: %v, %v", entries, err)
	}

}

func TestAnimationAsGIFOriginalShortSticker(t *testing.T) {
	path := os.Getenv("TG_VK_TEST_WEBM_FIXTURE")
	if path == "" {
		t.Skip("requires TG_VK_TEST_WEBM_FIXTURE")
	}
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if hash := fmt.Sprintf("%x", sha256.Sum256(source)); hash != "f6d9cbfd33d82fd2941a273c8c010aaf0d7678f689ef94e7f95dd8c2a4caea19" {
		t.Fatalf("unexpected WEBM SHA-256: %s", hash)
	}

	output, err := animationAsGIF(t.Context(), source, true)

	result := decodedCommentGIF(t, output, err)
	if len(result.Image) != 1 || result.Config.Width != 480 || result.Config.Height != 467 ||
		result.Delay[0] <= 0 || result.Delay[0] > 10 {
		t.Fatalf("frames=%d size=%dx%d delays=%v", len(result.Image), result.Config.Width, result.Config.Height, result.Delay)
	}
	if _, _, _, alpha := result.Image[0].At(0, 0).RGBA(); alpha != 0xffff {
		t.Fatalf("opaque original became transparent: alpha=%d", alpha)
	}
}

func TestAnimationAsGIFPreservesShortWEBMFrames(t *testing.T) {
	for _, tc := range []struct {
		name        string
		colors      string
		fps         int
		transparent bool
		wantOrder   string
	}{
		{name: "one opaque frame", colors: "r", fps: 30, wantOrder: "r"},
		{name: "one transparent frame", colors: "r", fps: 30, transparent: true, wantOrder: "r"},
		{name: "short animation", colors: "rrbb", fps: 30, transparent: true, wantOrder: "rb"},
		{name: "ordinary animation", colors: "rrrrrrrrrrggggggggggbbbbbbbbbb", fps: 30, transparent: true, wantOrder: "rgb"},
		{name: "ordinary lower frame rate", colors: "rrrgggbbb", fps: 10, wantOrder: "rgb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := commentWEBMFixture(t, tc.colors, tc.fps, tc.transparent)

			output, err := animationAsGIF(t.Context(), source, true)

			result := decodedCommentGIF(t, output, err)
			if result.Config.Width != 32 || result.Config.Height != 24 {
				t.Fatalf("aspect ratio changed: %dx%d", result.Config.Width, result.Config.Height)
			}
			var order []byte
			for i, frame := range result.Image {
				r, g, b, alpha := frame.At(8, 8).RGBA()
				if alpha != 0xffff {
					t.Fatalf("frame %d lost opaque foreground: alpha=%d", i, alpha)
				}
				_, _, _, background := frame.At(24, 8).RGBA()
				if (background == 0) != tc.transparent {
					t.Fatalf("frame %d changed background transparency: alpha=%d", i, background)
				}
				switch {
				case r > g && r > b:
					order = append(order, 'r')
				case g > r && g > b:
					order = append(order, 'g')
				case b > r && b > g:
					order = append(order, 'b')
				default:
					t.Fatalf("frame %d lost its dominant color: RGB=(%d,%d,%d)", i, r, g, b)
				}
			}
			if got := string(slices.Compact(order)); got != tc.wantOrder {
				t.Fatalf("frame order = %q, want %q", got, tc.wantOrder)
			}
			if len(tc.colors) == 1 && len(result.Image) != 1 {
				t.Fatalf("frames=%d, want 1", len(result.Image))
			}
			delay := 0
			for _, frameDelay := range result.Delay {
				delay += frameDelay
			}
			want := len(tc.colors) * 100
			// Допуск учитывает один шаг 15 FPS и округление GIF до сотых секунды.
			if errorTicks := delay*tc.fps - want; delay <= 0 || errorTicks > 7*tc.fps || errorTicks < -7*tc.fps {
				t.Fatalf("duration = %d cs, input = %d/%d s, delays=%v", delay, len(tc.colors), tc.fps, result.Delay)
			}
		})
	}
}

func commentWEBMFixture(t *testing.T, colors string, fps int, transparent bool) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg unavailable")
	}

	format := "yuv420p"
	if transparent {
		format = "yuva420p"
	}

	const width, height = 32, 24
	var raw bytes.Buffer
	for _, primary := range colors {
		var rgb [3]uint8
		rgb[bytes.IndexByte([]byte("rgb"), byte(primary))] = 255
		y, cb, cr := color.RGBToYCbCr(rgb[0], rgb[1], rgb[2])
		raw.Write(bytes.Repeat([]byte{y}, width*height))
		raw.Write(bytes.Repeat([]byte{cb}, width*height/4))
		raw.Write(bytes.Repeat([]byte{cr}, width*height/4))
		if transparent {
			row := make([]byte, width)
			for x := range width / 2 {
				row[x] = 255
			}
			raw.Write(bytes.Repeat(row, height))
		}
	}

	target := filepath.Join(t.TempDir(), "synthetic.webm")
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-f", "rawvideo", "-pixel_format", format, "-video_size", "32x24", "-framerate", fmt.Sprint(fps),
		"-i", "pipe:0", "-c:v", "libvpx-vp9", "-lossless", "1", "-threads", "1", "-pix_fmt", format, target)
	cmd.Stdin = &raw
	if logs, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prepare WEBM fixture: %v: %s", err, logs)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func decodedCommentGIF(t *testing.T, data []byte, conversionErr error) *gif.GIF {
	t.Helper()
	if conversionErr != nil {
		t.Fatal(conversionErr)
	}
	result, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	return result
}
