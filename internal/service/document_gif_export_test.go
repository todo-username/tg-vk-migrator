package service

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestExportDocumentGIF(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	ctx := t.Context()
	pool := openIsolatedAuditDB(t)()
	if err := repository.RunMigrations(pool); err != nil {
		t.Fatal(err)
	}
	posts, comments := repository.NewPostRepository(pool), repository.NewCommentRepository(pool)
	post := &domain.Post{TelegramChannelID: 12, VKGroupID: 9, TelegramMessageID: 2791,
		Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 1469); err != nil {
		t.Fatal(err)
	}
	comment := &domain.Comment{PostID: post.ID, TelegramMessageID: 2917, Status: domain.StatusPending, CreatedAt: time.Unix(2, 0)}
	if err := comments.Create(ctx, comment); err != nil {
		t.Fatal(err)
	}
	rows, err := comments.GetAllByPostID(ctx, post.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("seed comment: %v", err)
	}

	const slot = "2917:0"
	id := rows[0].ID
	if err := comments.BeginCommentMediaUpload(ctx, id, slot); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	input, key := filepath.Join(dir, "source.mp4"), filepath.Join(dir, "key")
	if err := os.WriteFile(key, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if logs, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"color=red:s=16x16:d=0.2", "-c:v", "mpeg4", input).CombinedOutput(); err != nil {
		t.Fatalf("create MP4 fixture: %v %s", err, logs)
	}
	mp4, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	gif, err := animationAsGIF(ctx, mp4, false)
	if err != nil {
		t.Fatal(err)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(gif))
	journal := NewDocumentJournal(key)
	target := DocumentCaptchaTarget{Channel: 12, Group: 9, Post: post.ID, VKPost: 1469, Comment: id, TGPost: 2791, TGMedia: 2917}

	for _, name := range []string{"match", "size", "SHA-256", "channel", "group", "post", "TG post", "VK post", "comment", "media", "slot", "existing file"} {
		t.Run(name, func(t *testing.T) {
			request := target
			state := vk.DocumentSaveState{Stage: "captcha", Title: "original.gif", Size: len(gif), Hash: hash}
			switch name {
			case "size":
				state.Size++
			case "SHA-256":
				state.Hash = strings.Repeat("0", 64)
			case "channel":
				request.Channel++
			case "group":
				request.Group++
			case "post":
				request.Post++
			case "TG post":
				request.TGPost++
			case "VK post":
				request.VKPost++
			case "comment":
				request.Comment++
			case "media":
				request.TGMedia++
			case "slot":
				request.Index++
			}
			if err := journal.Writer(comments, 9, id, slot)(ctx, state); err != nil {
				t.Fatal(err)
			}
			before, err := comments.ReadDocumentSave(ctx, id, slot)
			if err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(t.TempDir(), "output.gif")
			if name == "existing file" {
				if err := os.WriteFile(output, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			report, exportErr := ExportDocumentGIF(ctx, comments, journal, request, input, output)

			after, err := comments.ReadDocumentSave(ctx, id, slot)
			if err != nil || after != before {
				t.Fatal("export changed the reservation or journal")
			}
			got, readErr := os.ReadFile(output)
			switch name {
			case "match":
				if exportErr != nil || readErr != nil || string(got) != string(gif) ||
					!strings.Contains(report, "original.gif") || !strings.Contains(report, hash) {
					t.Fatalf("export did not reproduce the GIF: %v, %v", exportErr, readErr)
				}
			case "existing file":
				if exportErr == nil || string(got) != "keep" {
					t.Fatal("existing output was overwritten")
				}
			default:
				if exportErr == nil || !os.IsNotExist(readErr) {
					t.Fatal("invalid source or target produced a file")
				}
				if (name == "size" || name == "SHA-256") && (!strings.Contains(exportErr.Error(), hash) ||
					!strings.Contains(exportErr.Error(), state.Hash) || !strings.Contains(exportErr.Error(), fmt.Sprint(state.Size))) {
					t.Fatal("mismatch report omitted the evidence")
				}
			}
		})
	}
}
