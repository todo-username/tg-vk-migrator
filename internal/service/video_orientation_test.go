package service

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestUploadOrdinaryVideoPreservesOrientationAndAudio(t *testing.T) {
	for _, binary := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s unavailable", binary)
		}
	}
	for _, tc := range []struct {
		name, size, rotation string
		width, height, angle int
		sar                  string
	}{
		{"portrait", "90x160", "0", 90, 160, 0, "1:1"},
		{"landscape anamorphic", "160x90", "0", 160, 90, 0, "4:3"},
		{"round square", "96x96", "0", 96, 96, 0, "1:1"},
		{"portrait via display matrix", "160x90", "90", 160, 90, 90, "1:1"},
		{"portrait via reverse display matrix", "160x90", "270", 160, 90, -90, "1:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			original, rotated, uploaded := filepath.Join(dir, "original.mp4"), filepath.Join(dir, "rotated.mp4"), filepath.Join(dir, "uploaded.mp4")
			run := func(args ...string) {
				t.Helper()
				if output, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
					t.Fatalf("ffmpeg: %v: %s", err, output)
				}
			}
			run("-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s="+tc.size+":d=0.3",
				"-f", "lavfi", "-i", "sine=d=0.3", "-vf", "setsar="+strings.Replace(tc.sar, ":", "/", 1),
				"-c:v", "libx264", "-threads:v", "1", "-c:a", "aac", original)
			run("-nostdin", "-loglevel", "error", "-display_rotation:v:0", tc.rotation, "-i", original, "-c", "copy", rotated)
			data, err := os.ReadFile(rotated)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			file := &telegram.DownloadedFile{Type: domain.MediaTypeVideo, Data: data, FileName: "original.mp4"}
			svc := postMediaService(file, &MockVKClient{
				UploadVideoFunc: func(_ context.Context, groupID int64, payload []byte, name string) (string, string, error) {
					calls++
					if groupID != 9 || name != "original.mp4" || !bytes.Equal(payload, data) {
						t.Fatalf("upload altered video or target: group=%d, name=%s, size=%d", groupID, name, len(payload))
					}
					return "video", "-9_1", os.WriteFile(uploaded, payload, 0600)
				},
			})

			got, _, err := svc.processMedia(ctx, &domain.Post{ID: 2, VKGroupID: 9, MediaCount: 1})

			if err != nil || !slices.Equal(got, []string{"video-9_1"}) || calls != 1 {
				t.Fatalf("загрузка: %v, ошибка %v, вызовов %d", got, err, calls)
			}
			output, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_streams", "-of", "json", uploaded).Output()
			if err != nil {
				t.Fatal(err)
			}
			var probe struct {
				Streams []struct {
					Type          string `json:"codec_type"`
					Width, Height int
					SAR           string                   `json:"sample_aspect_ratio"`
					SideData      []struct{ Rotation int } `json:"side_data_list"`
				}
			}
			if err := json.Unmarshal(output, &probe); err != nil {
				t.Fatal(err)
			}
			if len(probe.Streams) != 2 || probe.Streams[0].Type != "video" || probe.Streams[1].Type != "audio" {
				t.Fatalf("expected video and audio streams: %s", output)
			}
			video := probe.Streams[0]
			rotation := 0
			for _, side := range video.SideData {
				rotation += side.Rotation
			}
			if video.Width != tc.width || video.Height != tc.height || video.SAR != tc.sar || rotation != tc.angle {
				t.Fatalf("probe = %dx%d SAR=%s rotation=%d", video.Width, video.Height, video.SAR, rotation)
			}
		})
	}
}
