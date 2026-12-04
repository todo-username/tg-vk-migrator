package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareStoryPreservesRotatedAnamorphicContent(t *testing.T) {
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s unavailable", name)
		}
	}
	dir := t.TempDir()
	input, rotated, output := filepath.Join(dir, "input.mp4"), filepath.Join(dir, "rotated.mp4"), filepath.Join(dir, "output.mp4")
	run := func(binary string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), binary, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", binary, err, out)
		}
		return string(out)
	}
	run("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=white:s=160x90:d=0.25",
		"-f", "lavfi", "-i", "sine=d=0.25", "-vf", "setsar=2/1", "-c:v", "libx264", "-c:a", "aac", input)
	run("ffmpeg", "-v", "error", "-display_rotation:v:0", "90", "-i", input, "-c", "copy", rotated)
	source, err := os.ReadFile(rotated)
	if err != nil {
		t.Fatal(err)
	}

	story, err := prepareStoryMedia(t.Context(), true, source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, story, 0600); err != nil {
		t.Fatal(err)
	}

	probe := run("ffprobe", "-v", "error", "-show_entries", "stream=codec_type,width,height,sample_aspect_ratio", "-of", "compact", output)
	if !strings.Contains(probe, "width=720|height=1280|sample_aspect_ratio=1:1") || !strings.Contains(probe, "codec_type=audio") {
		t.Fatalf("story streams: %s", probe)
	}
	bounds := run("ffmpeg", "-hide_banner", "-i", output, "-vf", "bbox", "-frames:v", "1", "-an", "-f", "null", "-")
	if !strings.Contains(bounds, "w:360 h:1280") {
		t.Fatalf("expected visible DAR 9:32 in vertical canvas: %s", bounds)
	}
}
