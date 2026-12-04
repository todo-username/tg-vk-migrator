package service

import (
	"bytes"
	"context"
	"os/exec"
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
	wav := audioFixture(t, "-c:a", "pcm_s16le", "-f", "wav", "pipe:1")
	var previousFrame []byte
	for _, tc := range []struct {
		name, filename, label, title, detail, duration, accent string
		seconds                                                int
		metadata                                               telegram.AudioMetadata
	}{
		{"voice", "same.wav", "Telegram", "Голосовое сообщение", "Канал", "0:07", "0x65DECA", 7,
			telegram.AudioMetadata{Voice: true, Source: "Канал", DurationSeconds: 7}},
		{"music", "same.wav", "Музыка", "Песня %{literal}: 'тест'", "Исполнитель", "0:02", "0xC4A5FF", 2,
			telegram.AudioMetadata{Title: "Песня %{literal}: 'тест'", Performer: "Исполнитель"}},
		{"file name fallback", "Запись.wav", "Аудио", "Запись", "", "0:02", "0xC4A5FF", 2, telegram.AudioMetadata{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := &telegram.DownloadedFile{Type: domain.MediaTypeAudio, MimeType: "audio/wav", FileName: tc.filename, Data: wav, Audio: tc.metadata}
			card := makeAudioCard(file, tc.seconds)
			if card.label != tc.label || card.title != tc.title || card.detail != tc.detail || card.duration != tc.duration || card.accent != tc.accent {
				t.Fatalf("unexpected card: %+v", card)
			}
			var mp4 []byte
			calls := 0
			svc := &MigrationService{vkClient: &MockVKClient{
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
			}}
			kind, id, err := svc.uploadMedia(t.Context(), 9, file)
			if err != nil || kind != "video" || id != "-9_42" || calls != 1 {
				t.Fatalf("upload = %q %q %v, calls=%d", kind, id, err, calls)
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
