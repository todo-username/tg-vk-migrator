package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"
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
	mp3, err := audioAsMP3(ctx, voice)
	if err != nil {
		t.Fatal(err)
	}
	if kind := http.DetectContentType(mp3); kind != "audio/mpeg" {
		t.Fatalf("ожидался MP3, получено %s", kind)
	}
	m4a, err := audioAsM4A(ctx, voice)
	if err != nil {
		t.Fatal(err)
	}
	audioCheck := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-i", "pipe:0",
		"-map", "0:a:0", "-f", "null", "-")
	audioCheck.Stdin = bytes.NewReader(m4a)
	if logs, err := audioCheck.CombinedOutput(); err != nil {
		t.Fatalf("M4A должен содержать звук: %v: %s", err, logs)
	}
	video, err := audioAsVideo(ctx, voice)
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
