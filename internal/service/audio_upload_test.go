package service

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func TestAudioUploadUnclassifiedTimeoutDoesNotAttemptFallback(t *testing.T) {
	calls := 0
	svc := &MigrationService{vkClient: &MockVKClient{
		UploadDocumentFunc: func(context.Context, int64, []byte, string) (string, string, error) {
			calls++
			return "", "", context.DeadlineExceeded
		},
		UploadVideoFunc: func(context.Context, int64, []byte, string) (string, string, error) {
			t.Fatal("fallback after ambiguous document upload")
			return "", "", nil
		},
	}}
	_, _, err := svc.uploadMedia(t.Context(), 9, &telegram.DownloadedFile{Type: domain.MediaTypeAudio, Data: []byte("ID3 synthetic"), FileName: "audio.mp3"})
	if err != context.DeadlineExceeded || calls != 1 {
		t.Fatalf("error=%v, calls=%d, deadline=%v", err, calls, errors.Is(err, context.DeadlineExceeded))
	}
}

func TestAudioUploadFallsBackOnlyAfterConfirmedFormatRejections(t *testing.T) {
	for _, binary := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s unavailable", binary)
		}
	}
	mp3, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=d=0.25",
		"-c:a", "libmp3lame", "-f", "mp3", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	svc := &MigrationService{vkClient: &MockVKClient{
		UploadDocumentFunc: func(_ context.Context, _ int64, _ []byte, name string) (string, string, error) {
			calls = append(calls, name)
			return "", "", &api.UploadError{Err: "wrong_" + strings.TrimPrefix(filepath.Ext(name), ".") + "_file"}
		},
		UploadVideoFunc: func(ctx context.Context, _ int64, payload []byte, name string) (string, string, error) {
			calls = append(calls, name)
			probe := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", "pipe:0")
			probe.Stdin = bytes.NewReader(payload)
			types, err := probe.CombinedOutput()
			if err != nil || !strings.Contains(string(types), "audio") || !strings.Contains(string(types), "video") {
				t.Fatalf("fallback must contain audio and video: %q, %v", types, err)
			}
			return "video", "-9_42", nil
		},
	}}

	kind, id, err := svc.uploadMedia(t.Context(), 9, &telegram.DownloadedFile{Type: domain.MediaTypeAudio, Data: mp3, FileName: "voice.mp3"})

	if err != nil || kind != "video" || id != "-9_42" || !slices.Equal(calls, []string{"voice.mp3", "voice.m4a", "voice.mp4"}) {
		t.Fatalf("upload = %q %q %v, calls=%v", kind, id, err, calls)
	}
}
