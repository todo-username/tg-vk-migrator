package service

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

func audioFixture(t *testing.T, args ...string) []byte {
	t.Helper()
	for _, binary := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s unavailable", binary)
		}
	}
	return runAudioTool(t, nil, "ffmpeg", append([]string{"-v", "error", "-f", "lavfi", "-i", "sine=d=1.28", "-ac", "2"}, args...)...)
}

func runAudioTool(t *testing.T, data []byte, name string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), name, args...)
	cmd.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v: %s", name, err, stderr.String())
	}
	return output
}

func TestAudioUploadTemplates(t *testing.T) {
	cases := []struct {
		name, filename, label, title, detail, duration, accent string
		seconds                                                int
		metadata                                               telegram.AudioMetadata
	}{
		{"voice", "same.wav", "Голосовое", "Голосовое сообщение", "Канал Telegram", "0:07", "0x65DECA", 7,
			telegram.AudioMetadata{Voice: true, Source: "Канал Telegram", DurationSeconds: 7}},
		{"music", "same.wav", "Музыка", "Telegram %{literal}: 'тест'", "Исполнитель Telegram", "0:02", "0xC4A5FF", 2,
			telegram.AudioMetadata{Title: "Telegram %{literal}: 'тест'", Performer: "Исполнитель Telegram"}},
		{"title alone", "same.wav", "Аудио", "Запись Telegram", "", "0:02", "0xC4A5FF", 2,
			telegram.AudioMetadata{Title: "Запись Telegram"}},
		{"file name fallback", "Запись.wav", "Аудио", "Запись", "", "0:02", "0xC4A5FF", 2, telegram.AudioMetadata{}},
	}

	t.Run("карточка", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				file := &telegram.DownloadedFile{FileName: tc.filename, Audio: tc.metadata}
				filterDir := t.TempDir()

				card := makeAudioCard(file, tc.seconds)
				filter, err := card.videoFilter(filterDir)

				if err != nil {
					t.Fatal(err)
				}
				for name, want := range map[string]string{"label": tc.label, "title": tc.title, "detail": tc.detail, "duration": tc.duration} {
					if want == "" {
						continue
					}
					got, err := os.ReadFile(filepath.Join(filterDir, name))
					if err != nil || string(got) != want {
						t.Fatalf("rendered %s = %q, want %q, err = %v", name, got, want, err)
					}
				}
				if !strings.Contains(filter, "s=640x360:r=25") || !strings.Contains(filter, "showwaves=s=536x88") {
					t.Fatalf("card canvas or waveform changed: %s", filter)
				}
				if card.label != tc.label || card.title != tc.title || card.detail != tc.detail || card.duration != tc.duration || card.accent != tc.accent {
					t.Fatalf("unexpected card: %+v", card)
				}
			})
		}
	})

	t.Run("загрузка видео", func(t *testing.T) {
		wav := audioFixture(t, "-c:a", "pcm_s16le", "-f", "wav", "pipe:1")
		var previousFrame []byte
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				file := &telegram.DownloadedFile{Type: domain.MediaTypeAudio, MimeType: "audio/wav", FileName: tc.filename, Data: wav, Audio: tc.metadata}
				var mp4 []byte
				calls := 0
				svc := postMediaService(file, &MockVKClient{
					UploadDocumentFunc: func(context.Context, int64, []byte, string) (string, string, error) {
						t.Fatal("audio attempted a document upload")
						return "", "", nil
					},
					UploadVideoFunc: func(_ context.Context, groupID int64, data []byte, name string) (string, string, error) {
						calls++
						if groupID != 9 || name != mediaFileName(tc.filename, ".mp4") {
							t.Fatalf("video upload %d %q", groupID, name)
						}
						mp4 = data
						return "video", "-9_42", nil
					},
				})

				got, _, err := svc.processMedia(t.Context(), &domain.Post{ID: 2, VKGroupID: 9, MediaCount: 1})

				if err != nil || !slices.Equal(got, []string{"video-9_42"}) || calls != 1 {
					t.Fatalf("загрузка: %v, ошибка %v, вызовов %d", got, err, calls)
				}
				frame := runAudioTool(t, mp4, "ffmpeg", "-v", "error", "-i", "pipe:0",
					"-map", "0:v:0", "-frames:v", "1", "-f", "framemd5", "pipe:1")
				if bytes.Equal(previousFrame, frame) {
					t.Fatal("different templates rendered identical frames")
				}
				previousFrame = frame
				streams := runAudioTool(t, mp4, "ffprobe", "-v", "error", "-show_entries",
					"stream=codec_name,sample_rate,channels,duration", "-of", "csv=p=0", "pipe:0")
				_, durationField, found := strings.Cut(strings.TrimSpace(string(streams)), "aac,44100,2,")
				duration, durationErr := strconv.ParseFloat(durationField, 64)
				if !strings.Contains(string(streams), "h264") || !found || durationErr != nil || duration < 1.25 || duration > 1.31 {
					t.Fatalf("unexpected streams: %s", streams)
				}
				again, err := audioAsVideo(t.Context(), file)
				if err != nil || !bytes.Equal(again, mp4) {
					t.Fatalf("repeated conversion differs: %v", err)
				}
			})
		}
	})
}

func TestAudioCopiesAACLC(t *testing.T) {
	aac := audioFixture(t, "-ar", "48000", "-c:a", "aac", "-b:a", "224k", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", "pipe:1")
	mp4, err := audioAsVideo(t.Context(), &telegram.DownloadedFile{Data: aac, FileName: "audio.m4a"})
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-v", "error", "-select_streams", "a:0", "-show_packets", "-show_entries",
		"packet=data_hash", "-show_data_hash", "sha256", "-of", "csv=p=0", "pipe:0"}
	before, after := runAudioTool(t, aac, "ffprobe", args...), runAudioTool(t, mp4, "ffprobe", args...)
	if len(before) == 0 || !bytes.Equal(before, after) {
		t.Fatalf("AAC packet hashes differ (before=%d bytes, after=%d bytes)", len(before), len(after))
	}
}

func TestAudioVideoKeepsLongRecording(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.m4a")
	runAudioTool(t, nil, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=d=187", "-c:a", "aac", "-b:a", "192k", source)
	input, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	mp4, err := audioAsVideo(t.Context(), &telegram.DownloadedFile{
		Data: input, FileName: "music.m4a",
		Audio: telegram.AudioMetadata{Title: "Track", Performer: "Artist", DurationSeconds: 187},
	})
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "full.mp4")
	if err := os.WriteFile(output, mp4, 0600); err != nil {
		t.Fatal(err)
	}
	probe := runAudioTool(t, nil, "ffprobe", "-v", "error", "-show_entries", "stream=codec_type,duration",
		"-of", "csv=p=0", output)
	durations := map[string]float64{}
	for _, line := range strings.Split(strings.TrimSpace(string(probe)), "\n") {
		kind, raw, _ := strings.Cut(line, ",")
		durations[kind], err = strconv.ParseFloat(raw, 64)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []string{"audio", "video"} {
		if duration := durations[kind]; duration < 186.8 || duration > 187.2 {
			t.Fatalf("%s duration = %.3f, expected 187 seconds", kind, duration)
		}
	}
	t.Logf("187-second source: audio=%.3fs video=%.3fs", durations["audio"], durations["video"])

	runAudioTool(t, nil, "ffmpeg", "-v", "error", "-i", output, "-t", "61", "-c", "copy", filepath.Join(dir, "cut.mp4"))
	shortened, err := probeAudioVideo(t.Context(), dir, "cut.mp4", "mov", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := checkAudioVideoDuration(187, shortened); err == nil {
		t.Fatal("61-second output passed the duration check")
	}
}

func TestAudioVideoDurationWithStreamedWebM(t *testing.T) {
	input := audioFixture(t, "-c:a", "libopus", "-f", "webm", "pipe:1")
	if _, err := audioAsVideo(t.Context(), &telegram.DownloadedFile{Data: input, FileName: "audio.webm"}); err != nil {
		t.Fatal(err)
	}
}
