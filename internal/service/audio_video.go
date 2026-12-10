package service

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/telegram-vk-migrator/pkg/telegram"
)

const supportedAudioFormats = "ogg,mp3,wav,flac,aac,mov,matroska,webm,aiff,amr"

type audioStream struct {
	Type       string `json:"codec_type"`
	Codec      string `json:"codec_name"`
	Profile    string `json:"profile"`
	Channels   int    `json:"channels"`
	SampleRate string `json:"sample_rate"`
	Duration   string `json:"duration"`
}

type audioCard struct {
	label, title, detail, duration string
	background, panel, accent      string
}

func makeAudioCard(file *telegram.DownloadedFile, duration int) audioCard {
	card := audioCard{
		label: "Аудио", title: strings.TrimSpace(file.Audio.Title), detail: strings.TrimSpace(file.Audio.Performer),
		background: "0x191528", panel: "0x29213D", accent: "0xC4A5FF",
	}
	if card.detail != "" {
		card.label = "Музыка"
	}

	if card.title == "" {
		name := filepath.Base(strings.ReplaceAll(file.FileName, "\\", "/"))
		if name != "." && name != "/" {
			card.title = strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
		}

		if card.title == "" {
			card.title = "Аудиофайл"
		}
	}

	if file.Audio.Voice {
		card.label, card.title = "Голосовое", "Голосовое сообщение"
		card.detail = strings.TrimSpace(file.Audio.Source)
		card.background, card.panel, card.accent = "0x10232C", "0x193641", "0x65DECA"
	}

	if duration > 0 {
		card.duration = fmt.Sprintf("%d:%02d", duration/60, duration%60)

		if duration >= 3600 {
			card.duration = fmt.Sprintf("%d:%02d:%02d", duration/3600, duration/60%60, duration%60)
		}
	}

	return card
}

func audioAsVideo(ctx context.Context, file *telegram.DownloadedFile) ([]byte, error) {
	dir, err := os.MkdirTemp(os.Getenv("FFMPEG_TEMP_DIR"), "migrator-audio-")
	if err != nil {
		return nil, fmt.Errorf("create audio temporary directory: %w", err)
	}

	defer os.RemoveAll(dir)

	if err := os.WriteFile(filepath.Join(dir, "input"), file.Data, 0600); err != nil {
		return nil, err
	}

	input, err := probeAudioVideo(ctx, dir, "input", supportedAudioFormats, "a:0")
	if err != nil {
		return nil, err
	}

	if len(input.Streams) == 0 {
		return nil, fmt.Errorf("input has no audio stream")
	}

	stream := input.Streams[0]
	sourceDuration := mediaDuration(stream.Duration, input.Format.Duration)
	duration := file.Audio.DurationSeconds
	if duration <= 0 {
		duration = int(math.Ceil(sourceDuration))
	}

	if sourceDuration == 0 {
		sourceDuration, err = probeAudioSamples(ctx, dir, stream.SampleRate)
		if err != nil {
			return nil, err
		}
	}

	card := makeAudioCard(file, duration)
	filter, err := card.videoFilter(dir)
	if err != nil {
		return nil, err
	}

	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-protocol_whitelist", "file",
		"-format_whitelist", supportedAudioFormats, "-i", "input",
		"-filter_complex_threads", "1", "-filter_complex", filter, "-map", "[card]", "-map", "0:a:0",
		"-map_metadata", "-1", "-map_chapters", "-1",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-threads:v", "1"}
	if stream.Codec == "aac" && stream.Profile == "LC" {
		args = append(args, "-c:a", "copy")
	} else {
		bitratePerChannel := 96
		if file.Audio.Voice {
			bitratePerChannel = 64
		}

		bitrate := min(max(1, stream.Channels)*bitratePerChannel, 512)
		args = append(args, "-c:a", "aac", "-b:a", fmt.Sprintf("%dk", bitrate))
	}

	args = append(args, "-shortest", "-movflags", "+faststart", "output.mp4")
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Dir = dir

	if logs, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(string(logs)))
	}

	output, err := probeAudioVideo(ctx, dir, "output.mp4", "mov", "")
	if err != nil {
		return nil, err
	}

	if err := checkAudioVideoDuration(sourceDuration, output); err != nil {
		return nil, err
	}

	return os.ReadFile(filepath.Join(dir, "output.mp4"))
}

type audioVideoProbe struct {
	Streams []audioStream
	Format  struct{ Duration string }
}

func probeAudioVideo(ctx context.Context, dir, name, formats, selection string) (audioVideoProbe, error) {
	args := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", formats}
	if selection != "" {
		args = append(args, "-select_streams", selection)
	}

	args = append(args, "-show_entries", "stream=codec_type,codec_name,profile,channels,sample_rate,duration:format=duration", "-of", "json", name)
	probe := exec.CommandContext(ctx, "ffprobe", args...)
	probe.Dir = dir
	var info audioVideoProbe

	data, err := probe.Output()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			return info, fmt.Errorf("ffprobe %s: %w: %s", name, err, strings.TrimSpace(string(failure.Stderr)))
		}

		return info, fmt.Errorf("ffprobe %s: %w", name, err)
	}

	if err := json.Unmarshal(data, &info); err != nil {
		return info, fmt.Errorf("read ffprobe metadata for %s: %w", name, err)
	}

	return info, nil
}

// В заголовках потоковых контейнеров длительность может отсутствовать.
func probeAudioSamples(ctx context.Context, dir, sampleRate string) (float64, error) {
	rate, err := strconv.Atoi(sampleRate)
	if err != nil || rate <= 0 {
		return 0, fmt.Errorf("ffprobe could not determine the source audio sample rate")
	}

	probe := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file",
		"-format_whitelist", supportedAudioFormats, "-select_streams", "a:0",
		"-show_entries", "frame=nb_samples", "-of", "csv=p=0", "input")
	probe.Dir = dir

	data, err := probe.Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe source audio samples: %w", err)
	}

	var samples int64
	for line := range strings.SplitSeq(string(data), "\n") {
		raw, _, _ := strings.Cut(line, ",")
		count, err := strconv.ParseInt(raw, 10, 64)
		if err == nil && count > 0 {
			samples += count
		}
	}

	if samples == 0 {
		return 0, fmt.Errorf("ffprobe could not determine the source audio duration")
	}

	return float64(samples) / float64(rate), nil
}

func mediaDuration(values ...string) float64 {
	for _, raw := range values {
		if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds > 0 && seconds < math.MaxInt32 {
			return seconds
		}
	}

	return 0
}

func checkAudioVideoDuration(source float64, output audioVideoProbe) error {
	var audio, video float64
	for _, stream := range output.Streams {
		switch stream.Type {
		case "audio":
			audio = mediaDuration(stream.Duration)
		case "video":
			video = mediaDuration(stream.Duration)
		}
	}

	// Оценка длительности контейнера, дополнение AAC и последний кадр видео могут давать разные
	// значения.
	const tolerance = 0.25
	if audio == 0 || video == 0 || math.Abs(source-audio) > tolerance || math.Abs(source-video) > tolerance {
		return fmt.Errorf("MP4 duration differs from source audio: source %.3fs, audio %.3fs, video %.3fs", source, audio, video)
	}

	return nil
}

func (card audioCard) videoFilter(dir string) (string, error) {
	filter := fmt.Sprintf("color=c=%s:s=640x360:r=25,drawbox=x=28:y=28:w=584:h=304:color=%s:t=fill,"+
		"drawbox=x=52:y=53:w=4:h=22:color=%s:t=fill", card.background, card.panel, card.accent)

	for _, line := range []struct {
		name, text, x, color string
		y, size, limit       int
	}{
		{"label", card.label, "66", card.accent, 54, 19, 24},
		{"duration", card.duration, "588-tw", card.accent, 54, 19, 16},
		{"title", card.title, "52", "white", 105, 34, 48},
		{"detail", card.detail, "52", "0xE0DDE8", 159, 22, 56},
	} {
		if line.text == "" {
			continue
		}

		// Метаданные передаются как текст за пределами выражения фильтра.
		runes := []rune(strings.Join(strings.FieldsFunc(line.text, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}), " "))
		size := min(line.size, 536/max(1, min(len(runes), line.limit)))

		if len(runes) > line.limit {
			runes = append(runes[:line.limit-1], '…')
		}

		if err := os.WriteFile(filepath.Join(dir, line.name), []byte(string(runes)), 0600); err != nil {
			return "", err
		}

		filter += fmt.Sprintf(",drawtext=font=DejaVu Sans:textfile=%s:expansion=none:x=%s:y=%d:fontsize=%d:fontcolor=%s",
			line.name, line.x, line.y, size, line.color)
	}

	return filter + fmt.Sprintf("[background];[0:a:0]asetpts=PTS-STARTPTS,"+
		"showwaves=s=536x88:r=25:mode=cline:scale=sqrt:colors=%s,format=rgba[wave];"+
		"[background][wave]overlay=x=52:y=212[card]", card.accent), nil
}
