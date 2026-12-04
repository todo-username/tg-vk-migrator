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
	Codec    string `json:"codec_name"`
	Profile  string `json:"profile"`
	Channels int    `json:"channels"`
	Duration string `json:"duration"`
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
		card.label, card.title = "Telegram", "Голосовое сообщение"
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

	probe := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file",
		"-format_whitelist", supportedAudioFormats, "-select_streams", "a:0", "-show_entries",
		"stream=codec_name,profile,channels,duration:format=duration", "-of", "json", "input")
	probe.Dir = dir
	data, err := probe.Output()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("ffprobe: %w: %s", err, strings.TrimSpace(string(failure.Stderr)))
		}
		return nil, fmt.Errorf("ffprobe: %w", err)
	}
	var info struct {
		Streams []audioStream
		Format  struct{ Duration string }
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("read ffprobe audio metadata: %w", err)
	}
	if len(info.Streams) == 0 {
		return nil, fmt.Errorf("input has no audio stream")
	}

	stream := info.Streams[0]
	duration := file.Audio.DurationSeconds
	if duration <= 0 {
		for _, raw := range []string{stream.Duration, info.Format.Duration} {
			if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds > 0 && seconds < math.MaxInt32 {
				duration = int(math.Ceil(seconds))
				break
			}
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
	return os.ReadFile(filepath.Join(dir, "output.mp4"))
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
		// Metadata is literal text, never part of a filter expression.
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
