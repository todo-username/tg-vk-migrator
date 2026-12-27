package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func uploadVideoFixture(t *testing.T, args ...string) []byte {
	t.Helper()
	output := filepath.Join(t.TempDir(), "synthetic.mp4")
	command := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=s=48x64:r=12:d=1",
		"-f", "lavfi", "-i", "sine=f=440:r=48000:d=1", "-threads", "1",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac"}
	command = append(command, args...)
	runAudioTool(t, nil, "ffmpeg", append(command, output)...)

	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func TestPrepareUploadVideo(t *testing.T) {
	video := uploadVideoFixture(t)
	mdat := bytes.Index(video, []byte("mdat")) - 4
	if mdat < 0 {
		t.Fatal("synthetic MP4 has no mdat")
	}

	damaged := bytes.Clone(video)
	binary.BigEndian.PutUint32(damaged[mdat:], 16)
	unsupported := uploadVideoFixture(t, "-c:v", "mpeg4")

	for _, tc := range []struct {
		name      string
		data      []byte
		unchanged bool
		wantError bool
	}{
		{name: "correct MP4", data: video, unchanged: true},
		{name: "repair truncated mdat size", data: damaged},
		{name: "normalizes incompatible video", data: unsupported},
		{name: "missing MP4 metadata", data: video[:mdat+20], wantError: true},
		{name: "invalid container", data: []byte("invalid MP4"), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: "video.mp4", Data: tc.data}
			original := bytes.Clone(source.Data)

			result, err := prepareUploadVideo(t.Context(), source)

			if !bytes.Equal(source.Data, original) {
				t.Fatal("input bytes changed")
			}
			if tc.wantError {
				if !errors.Is(err, errInvalidUploadVideo) {
					t.Fatalf("invalid source accepted or wrong error: %v", err)
				}

				return
			}
			if err != nil || tc.unchanged != (result == source) {
				t.Fatalf("unexpected preparation result, unchanged=%t, err=%v", result == source, err)
			}

			path := filepath.Join(t.TempDir(), "result.mp4")
			if err := os.WriteFile(path, result.Data, 0600); err != nil {
				t.Fatal(err)
			}
			probe, err := probeUploadVideo(t.Context(), path)
			if err != nil || len(probe.Streams) != 2 || probe.Streams[0].CodecName != "h264" ||
				probe.Streams[0].Width != 48 || probe.Streams[0].Height != 64 || probe.Streams[1].CodecName != "aac" {
				t.Fatalf("unexpected output streams: %+v: %v", probe, err)
			}
			if _, err := decodeUploadVideo(t.Context(), path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPrepareUploadVideoPreservesVideoTracks(t *testing.T) {
	for _, codec := range []string{"libx264", "mpeg4"} {
		t.Run(codec, func(t *testing.T) {
			dir := t.TempDir()
			input, output := filepath.Join(dir, "source.mov"), filepath.Join(dir, "normalized.mp4")
			runAudioTool(t, nil, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=48x64:r=12:d=1",
				"-f", "lavfi", "-i", "testsrc2=s=64x48:r=12:d=1", "-map", "0:v", "-map", "1:v",
				"-c:v", codec, "-threads:v", "1", "-pix_fmt", "yuv420p", input)
			data, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			file := &telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: "source.mov", Data: data}

			normalized, err := prepareUploadVideo(t.Context(), file)

			if err != nil || normalized == file {
				t.Fatalf("MOV normalization = %v", err)
			}
			if err := os.WriteFile(output, normalized.Data, 0600); err != nil {
				t.Fatal(err)
			}
			probe, err := probeUploadVideo(t.Context(), output)
			if err != nil || len(probe.Streams) != 2 || probe.Streams[0].CodecName != "h264" || probe.Streams[1].CodecName != "h264" ||
				probe.Streams[0].Width != 48 || probe.Streams[0].Height != 64 || probe.Streams[1].Width != 64 || probe.Streams[1].Height != 48 {
				t.Fatalf("normalization lost or changed video tracks: %+v: %v", probe.Streams, err)
			}
		})
	}
}

func TestPublishChecksSavedWallVideoBeforeReuploading(t *testing.T) {
	payload := uploadVideoFixture(t)
	for _, tc := range []struct {
		name    string
		check   error
		wantNew bool
	}{
		{name: "ready"},
		{name: "deleted", check: vk.ErrWallVideoDeleted, wantNew: true},
		{name: "restricted", check: vk.ErrWallVideoRestricted},
		{name: "missing", check: vk.ErrWallVideoMissing},
		{name: "processing", check: vk.ErrWallVideoProcessing},
		{name: "unverified playback", check: vk.ErrWallVideoUnverified},
		{name: "expired token", check: api.ErrAuth},
		{name: "denied", check: api.ErrAccessVideo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := &telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: "video.mp4", Data: payload}
			client := &wallVideoCheckFixture{result: tc.check}
			client.UploadVideoFunc = func(_ context.Context, _ int64, data []byte, _ string) (string, string, error) {
				if !bytes.Equal(data, payload) {
					t.Fatal("valid replacement was changed")
				}

				client.uploads++

				return "video", "-9_43", nil
			}
			service := postMediaService(file, client)
			state := service.mediaRepo.(*postMediaState)
			state.media.Status, state.media.VKAttachmentType, state.media.VKAttachmentID = domain.StatusCompleted, "video", "-9_42"
			post := &domain.Post{ID: 2, VKGroupID: 9, MediaCount: 1}
			want, uploads := "video-9_42", 0
			if tc.wantNew {
				want, uploads = "video-9_43", 1
			}

			got, _, err := service.processMedia(t.Context(), post)

			if err != nil || len(got) != 1 || got[0] != want || client.uploads != uploads || client.checks != 1 {
				t.Fatalf("attachments=%v, error=%v, checks=%d, uploads=%d", got, err, client.checks, client.uploads)
			}
		})
	}
}

type wallVideoCheckFixture struct {
	MockVKClient
	result  error
	checks  int
	uploads int
}

func (c *wallVideoCheckFixture) CheckWallVideo(_ context.Context, ref string, _ bool) (string, error) {
	c.checks++

	return ref, c.result
}
