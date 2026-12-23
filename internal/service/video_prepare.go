package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/telegram-vk-migrator/pkg/telegram"
)

var errInvalidUploadVideo = errors.New("invalid video for VK upload")

const videoInputFormats = "mov,matroska,webm,avi,mpeg,mpegts,flv,ogg"

type uploadVideoProbe struct {
	Streams []struct {
		CodecType   string `json:"codec_type"`
		CodecName   string `json:"codec_name"`
		PixelFormat string `json:"pix_fmt"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	}
	Format struct {
		Names    string `json:"format_name"`
		Duration string `json:"duration"`
		Tags     struct {
			MajorBrand string `json:"major_brand"`
		}
	}
}

func prepareUploadVideo(ctx context.Context, file *telegram.DownloadedFile) (*telegram.DownloadedFile, error) {
	dir, err := os.MkdirTemp(os.Getenv("FFMPEG_TEMP_DIR"), "migrator-video-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	input := filepath.Join(dir, "input")
	if err := os.WriteFile(input, file.Data, 0600); err != nil {
		return nil, err
	}

	info, err := probeUploadVideo(ctx, input)
	repaired := false
	if err != nil && ctx.Err() == nil && !errors.Is(err, exec.ErrNotFound) {
		offset, size := brokenMP4MediaBox(file.Data)
		if size > 0 {
			handle, openErr := os.OpenFile(input, os.O_WRONLY, 0)
			if openErr != nil {
				return nil, openErr
			}

			var header [4]byte
			binary.BigEndian.PutUint32(header[:], size)
			_, writeErr := handle.WriteAt(header[:], int64(offset))
			if err := errors.Join(writeErr, handle.Close()); err != nil {
				return nil, err
			}

			info, err = probeUploadVideo(ctx, input)
			repaired = err == nil
		}
	}
	if err != nil {
		return nil, err
	}

	sourceDuration, err := decodeUploadVideo(ctx, input)
	if err != nil {
		return nil, err
	}
	if err := verifyUploadVideoDuration(info, sourceDuration); err != nil {
		return nil, err
	}

	h264, aac, webMCodecs := true, true, true
	for _, stream := range info.Streams {
		switch {
		case stream.CodecType == "video" && stream.Disposition.AttachedPic == 0:
			h264 = h264 && stream.CodecName == "h264" && stream.PixelFormat == "yuv420p"
			webMCodecs = webMCodecs && (stream.CodecName == "vp8" || stream.CodecName == "vp9")
		case stream.CodecType == "audio":
			aac = aac && stream.CodecName == "aac"
			webMCodecs = webMCodecs && (stream.CodecName == "opus" || stream.CodecName == "vorbis")
		}
	}

	brand := strings.TrimSpace(info.Format.Tags.MajorBrand)
	mp4 := strings.Contains(info.Format.Names, "mp4") && brand != "" && brand != "qt" && !strings.HasPrefix(brand, "3g")
	webM := strings.Contains(info.Format.Names, "webm") && strings.EqualFold(filepath.Ext(file.FileName), ".webm")
	if !repaired && ((h264 && aac && mp4) || (webMCodecs && webM)) {
		return file, nil
	}

	output := filepath.Join(dir, "output.mp4")
	args := videoFFmpegArgs(input)
	args = append(args, "-map", "0:V:0", "-map", "0:a?", "-sn", "-dn")
	args = append(args, "-c", "copy")
	if !h264 {
		// Сохраняем матрицу ориентации. При округлении до чётных размеров FFmpeg сохраняет видимые пропорции через SAR.
		args = append(args, "-vf", "scale=ceil(iw/2)*2:ceil(ih/2)*2",
			"-c:v", "libx264", "-threads:v", "2", "-preset", "veryfast", "-crf", "18",
			"-pix_fmt", "yuv420p", "-fps_mode", "passthrough")
	}
	if !aac {
		args = append(args, "-c:a", "aac", "-b:a", "192k")
	}

	if err := runVideoFFmpeg(ctx, append(args, "-movflags", "+faststart", output)...); err != nil {
		return nil, err
	}

	verified, err := probeUploadVideo(ctx, output)
	if err != nil {
		return nil, err
	}

	resultDuration, err := decodeUploadVideo(ctx, output)
	if err != nil {
		return nil, err
	}
	if err := verifyUploadVideoDuration(verified, resultDuration); err != nil {
		return nil, err
	}
	if math.Abs(sourceDuration-resultDuration) > math.Max(0.1, sourceDuration*0.01) {
		return nil, fmt.Errorf("%w: normalization changed the duration", errInvalidUploadVideo)
	}

	prepared := *file
	prepared.Data, err = os.ReadFile(output)
	prepared.MimeType = "video/mp4"
	prepared.FileName = mediaFileName(file.FileName, ".mp4")

	return &prepared, err
}

func probeUploadVideo(ctx context.Context, input string) (uploadVideoProbe, error) {
	var info uploadVideoProbe
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file",
		"-format_whitelist", videoInputFormats, "-show_streams", "-show_format", "-of", "json", input)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return info, ctx.Err()
	}
	if err != nil {
		return info, fmt.Errorf("%w: ffprobe: %w", errInvalidUploadVideo, err)
	}
	if diagnostics.Len() != 0 {
		return info, fmt.Errorf("%w: ffprobe reported a container error", errInvalidUploadVideo)
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return info, err
	}

	for _, stream := range info.Streams {
		if stream.CodecType == "video" && stream.Disposition.AttachedPic == 0 && stream.Width > 0 && stream.Height > 0 {
			return info, nil
		}
	}

	return info, fmt.Errorf("%w: missing video stream", errInvalidUploadVideo)
}

func videoFFmpegArgs(input string) []string {
	return []string{"-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file",
		"-format_whitelist", videoInputFormats, "-err_detect", "explode", "-threads", "2", "-noautorotate", "-i", input}
}

func decodeUploadVideo(ctx context.Context, input string) (float64, error) {
	args := append(videoFFmpegArgs(input), "-map", "0:V:0", "-map", "0:a?", "-abort_on", "empty_output_stream",
		"-stats_period", "10", "-progress", "pipe:1", "-f", "null", "-")
	output, err := exec.CommandContext(ctx, "ffmpeg", args...).Output()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, fmt.Errorf("%w: ffmpeg decode: %w", errInvalidUploadVideo, err)
	}

	var micros int64
	for _, line := range strings.Split(string(output), "\n") {
		if value, ok := strings.CutPrefix(line, "out_time_us="); ok {
			micros, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	if micros <= 0 {
		return 0, fmt.Errorf("%w: decoder produced no positive duration", errInvalidUploadVideo)
	}

	return float64(micros) / 1e6, nil
}

func verifyUploadVideoDuration(info uploadVideoProbe, decoded float64) error {
	if info.Format.Duration == "" || info.Format.Duration == "N/A" {
		return nil
	}

	duration, err := strconv.ParseFloat(info.Format.Duration, 64)
	if err != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) ||
		math.Abs(duration-decoded) > math.Max(0.25, duration*0.02) {
		return fmt.Errorf("%w: container duration does not match decoded content", errInvalidUploadVideo)
	}

	return nil
}

func runVideoFFmpeg(ctx context.Context, args ...string) error {
	if err := exec.CommandContext(ctx, "ffmpeg", args...).Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("%w: ffmpeg: %w", errInvalidUploadVideo, err)
	}

	return nil
}

// Исправляем только однозначную границу между mdat и последним moov; содержимое проверяет FFmpeg.
func brokenMP4MediaBox(data []byte) (int, uint32) {
	for pos := 0; pos+8 <= len(data); {
		size := int(binary.BigEndian.Uint32(data[pos:]))
		name := string(data[pos+4 : pos+8])
		if pos == 0 && name != "ftyp" {
			return 0, 0
		}
		if name == "mdat" && len(data)-pos >= 12 {
			index := bytes.LastIndex(data[pos+12:], []byte("moov")) + pos + 12
			if index < pos+12 || index+4 > len(data) {
				return 0, 0
			}

			start := index - 4
			tail := len(data) - start
			actual := start - pos
			if actual != size && size != 0 && size != 1 && tail >= 16 &&
				uint64(actual) <= math.MaxUint32 && uint64(tail) == uint64(binary.BigEndian.Uint32(data[start:])) {
				return pos, uint32(actual)
			}

			return 0, 0
		}
		if size < 8 || size > len(data)-pos {
			return 0, 0
		}

		pos += size
	}

	return 0, 0
}
