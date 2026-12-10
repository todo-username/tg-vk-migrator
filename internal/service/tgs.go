package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"image/gif"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

func tgsAsGIF(ctx context.Context, data []byte) ([]byte, error) {
	const maxJSONSize = 2 * 1024 * 1024
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("open TGS: %w", err)
	}

	defer reader.Close()

	raw, err := io.ReadAll(io.LimitReader(reader, maxJSONSize+1))
	if err != nil {
		return nil, fmt.Errorf("read TGS: %w", err)
	}

	if len(raw) > maxJSONSize {
		return nil, fmt.Errorf("TGS exceeds %d bytes of decompressed JSON", maxJSONSize)
	}

	var animation struct {
		First  float64 `json:"ip"`
		Last   float64 `json:"op"`
		FPS    float64 `json:"fr"`
		Width  int     `json:"w"`
		Height int     `json:"h"`
		Assets []struct {
			Image string `json:"p"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &animation); err != nil {
		return nil, fmt.Errorf("decode TGS animation: %w", err)
	}

	if animation.FPS <= 0 || animation.FPS > 120 || animation.Last <= animation.First ||
		(animation.Last-animation.First)/animation.FPS > 10 ||
		animation.Width <= 0 || animation.Width > 2048 || animation.Height <= 0 || animation.Height > 2048 {
		return nil, fmt.Errorf("invalid TGS animation dimensions or duration")
	}

	for _, asset := range animation.Assets {
		if asset.Image != "" {
			return nil, fmt.Errorf("TGS animation references an image asset")
		}
	}

	dir, err := os.MkdirTemp(os.Getenv("FFMPEG_TEMP_DIR"), "migrator-tgs-")
	if err != nil {
		return nil, fmt.Errorf("create TGS temporary directory: %w", err)
	}
	defer os.RemoveAll(dir)

	renderCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	prefix := filepath.Join(dir, "frame")
	cmd := exec.CommandContext(renderCtx, "lottieconverter", "-", prefix, "pngs", "256x256", "20")
	cmd.Stdin = bytes.NewReader(raw)

	if logs, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("render TGS frames: %w: %s", err, logs)
	}

	path := filepath.Join(dir, "output.gif")
	cmd = exec.CommandContext(renderCtx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "file", "-f", "image2", "-framerate", "20",
		"-pattern_type", "glob", "-i", prefix+"*.png", "-vf", gifPaletteFilter, "-gifflags", "0", "-loop", "0", path)

	if logs, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("encode transparent TGS GIF: %w: %s", err, logs)
	}

	output, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	if _, err := gif.DecodeConfig(bytes.NewReader(output)); err != nil {
		return nil, fmt.Errorf("invalid GIF from TGS renderer: %w", err)
	}

	return output, nil
}
