package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const supportedAudioFormats = "ogg,mp3,wav,flac,aac,mov,matroska,webm,aiff,amr"

func webPAsPNG(ctx context.Context, data []byte) ([]byte, error) {
	return convertMedia(ctx, data, ".png", []string{"-f", "webp_pipe"},
		[]string{"-frames:v", "1", "-pix_fmt", "rgba", "-threads", "1"})
}

func audioAsVideo(ctx context.Context, data []byte) ([]byte, error) {
	return convertMedia(ctx, data, ".mp4",
		[]string{"-format_whitelist", supportedAudioFormats},
		[]string{
			"-f", "lavfi", "-i", "color=c=black:s=320x240:r=10",
			"-map", "1:v:0", "-map", "0:a:0",
			"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-threads:v", "1",
			"-c:a", "aac", "-b:a", "96k", "-shortest", "-movflags", "+faststart",
		})
}

func audioAsMP3(ctx context.Context, data []byte) ([]byte, error) {
	return convertMedia(ctx, data, ".mp3", []string{"-format_whitelist", supportedAudioFormats},
		[]string{"-map", "0:a:0", "-c:a", "libmp3lame", "-q:a", "3"})
}

func audioAsM4A(ctx context.Context, data []byte) ([]byte, error) {
	return convertMedia(ctx, data, ".m4a", []string{"-format_whitelist", supportedAudioFormats},
		[]string{"-map", "0:a:0", "-c:a", "aac", "-b:a", "96k", "-movflags", "+faststart"})
}

const gifPaletteFilter = "format=rgba,split[a][b];[a]palettegen=reserve_transparent=1[p];[b][p]paletteuse=alpha_threshold=128"

func animationAsGIF(ctx context.Context, data []byte, webmSticker bool) ([]byte, error) {
	inputArgs := []string{"-format_whitelist", "mov,matroska,webm"}
	if webmSticker {
		// FFmpeg's native VP9 decoder ignores the WebM alpha plane.
		inputArgs = append(inputArgs, "-c:v", "libvpx-vp9")
	}
	return convertMedia(ctx, data, ".gif", inputArgs,
		[]string{"-an", "-vf", "fps=15,scale=w='min(480,iw)':h=-1:flags=lanczos," + gifPaletteFilter, "-gifflags", "0"})
}

// wallAnimationAsGIF keeps the source frame timing and visible proportions.
func wallAnimationAsGIF(ctx context.Context, data []byte, webmSticker bool) ([]byte, error) {
	inputArgs := []string{"-format_whitelist", "mov,matroska,webm"}
	if webmSticker {
		inputArgs = append(inputArgs, "-c:v", "libvpx-vp9")
	}
	const squarePixels = "scale=w='max(1,round(iw*if(gt(sar,0),sar,1)))':h=ih,setsar=1,"
	return convertMedia(ctx, data, ".gif", inputArgs,
		[]string{"-an", "-vf", squarePixels + gifPaletteFilter, "-fps_mode", "passthrough", "-gifflags", "0"})
}

func animationAsMP4(ctx context.Context, data []byte) ([]byte, error) {
	return convertMedia(ctx, data, ".mp4", []string{"-format_whitelist", "gif,mov,matroska,webm"},
		[]string{"-map", "0:v:0", "-an", "-vf", "pad=ceil(iw/2)*2:ceil(ih/2)*2",
			"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-threads", "1", "-movflags", "+faststart"})
}

func prepareStoryMedia(ctx context.Context, video bool, data []byte) ([]byte, error) {
	const portrait = "scale=w='max(2,trunc(min(720,1280*dar)/2)*2)':h='max(2,trunc(min(1280,720/dar)/2)*2)',pad=720:1280:(ow-iw)/2:(oh-ih)/2,setsar=1"
	if video {
		return convertMedia(ctx, data, ".mp4", []string{"-format_whitelist", "mov,matroska,webm"},
			[]string{"-map", "0:v:0", "-map", "0:a:0?", "-vf", portrait + ",fps=30",
				"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-threads:v", "1",
				"-c:a", "aac", "-movflags", "+faststart"})
	}
	return convertMedia(ctx, data, ".jpg", []string{"-format_whitelist", "jpeg_pipe,png_pipe,webp_pipe"},
		[]string{"-vf", portrait, "-frames:v", "1", "-q:v", "3", "-threads", "1"})
}

func convertMedia(ctx context.Context, data []byte, extension string, inputArgs, outputArgs []string) ([]byte, error) {
	dir, err := os.MkdirTemp(os.Getenv("FFMPEG_TEMP_DIR"), "migrator-media-")
	if err != nil {
		return nil, fmt.Errorf("create FFmpeg temporary directory: %w", err)
	}
	defer os.RemoveAll(dir)

	input := filepath.Join(dir, "input")
	output := filepath.Join(dir, "output"+extension)
	if err := os.WriteFile(input, data, 0600); err != nil {
		return nil, err
	}

	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-protocol_whitelist", "file"}
	args = append(args, inputArgs...)
	args = append(args, "-i", input)
	args = append(args, outputArgs...)
	args = append(args, output)
	if logs, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(string(logs)))
	}
	return os.ReadFile(output)
}

func mediaFileName(name, extension string) string {
	return strings.TrimSuffix(name, filepath.Ext(name)) + extension
}
