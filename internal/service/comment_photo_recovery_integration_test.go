package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestSavedSmallStickerCommentVerifiesExactPhoto(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width         int
		owner         int
		pixel         color.NRGBA
		badUpload     bool
		badCopy       bool
		jpegCopy      bool
		otherJPEG     bool
		wantReads     int
		wantDownloads int
		want          error
	}{
		{name: "exact composition", width: 4, owner: -9, pixel: color.NRGBA{R: 255, A: 255}, wantReads: 1, wantDownloads: 1},
		{name: "exact JPEG", width: 4, owner: -9, jpegCopy: true, wantReads: 1, wantDownloads: 1},
		{name: "JPEG same pixels with different bytes", width: 4, owner: -9, jpegCopy: true, otherJPEG: true, wantReads: 1, wantDownloads: 1, want: vk.ErrCommentPhotoUnverified},
		{name: "JPEG changed upload", width: 4, owner: -9, jpegCopy: true, badUpload: true, wantReads: 1, wantDownloads: 1, want: vk.ErrCommentPhotoUnverified},
		{name: "JPEG wrong dimensions", width: 5, owner: -9, jpegCopy: true, wantReads: 1, want: vk.ErrCommentPhotoUnverified},
		{name: "other image", width: 4, owner: -9, pixel: color.NRGBA{G: 255, A: 255}, wantReads: 1, wantDownloads: 1, want: vk.ErrCommentPhotoUnverified},
		{name: "wrong dimensions", width: 5, owner: -9, pixel: color.NRGBA{R: 255, A: 255}, wantReads: 1, wantDownloads: 1, want: vk.ErrCommentPhotoUnverified},
		{name: "changed upload", width: 4, owner: -9, pixel: color.NRGBA{R: 255, A: 255}, badUpload: true, wantReads: 1, wantDownloads: 1, want: vk.ErrCommentPhotoUnverified},
		{name: "truncated rendition", width: 4, owner: -9, pixel: color.NRGBA{R: 255, A: 255}, badCopy: true, wantReads: 1, want: vk.ErrCommentPhotoUnverified},
		{name: "wrong owner", width: 4, owner: -10, pixel: color.NRGBA{R: 255, A: 255}, wantReads: 2, want: vk.ErrCommentPublicationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			openDB := openIsolatedAuditDB(t)
			db := openDB()
			if err := repository.RunMigrations(db); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			// WEBP без потерь: один красный пиксель и семь прозрачных.
			sticker, err := base64.StdEncoding.DecodeString("UklGRh4AAABXRUJQVlA4TBEAAAAvA0AAEA8Q8x/zH4wJiOh/BAA=")
			if err != nil {
				t.Fatal(err)
			}
			source := telegram.DownloadedFile{Type: domain.MediaTypePhoto, FileName: "sticker.webp", Data: sticker}
			prepared, err := prepareUploadPhoto(ctx, &source)
			if err != nil {
				t.Fatal(err)
			}
			pngImage, err := png.Decode(bytes.NewReader(prepared.Data))
			if err != nil || pngImage.Bounds().Size() != image.Pt(4, 2) {
				t.Fatalf("prepared sticker: %v, error %v", pngImage, err)
			}
			if _, _, _, alpha := pngImage.At(1, 0).RGBA(); alpha != 0 {
				t.Fatal("PNG prepared for upload lost its transparency")
			}
			copyImage := image.NewNRGBA(image.Rect(0, 0, tc.width, 2))
			for y := range 2 {
				for x := range tc.width {
					copyImage.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
				}
			}
			copyImage.SetNRGBA(0, 0, tc.pixel)
			var copyData bytes.Buffer
			if err := png.Encode(&copyData, copyImage); err != nil {
				t.Fatal(err)
			}
			if tc.jpegCopy {
				// Эталонный JPEG для синтетического WEBP из этого теста, полученный cjpeg 3.1.3.
				encoded, err := base64.StdEncoding.DecodeString("/9j/4AAQSkZJRgABAQEASABIAAD/2wBDAAEBAQEBAQEBAQEBAQECAgMCAgICAgQDAwIDBQQFBQUEBAQFBgcGBQUHBgQEBgkGBwgICAgIBQYJCgkICgcICAj/2wBDAQEBAQICAgQCAgQIBQQFCAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAj/wAARCAACAAQDASIAAhEBAxEB/8QAFQABAQAAAAAAAAAAAAAAAAAAAAr/xAAaEAACAwEBAAAAAAAAAAAAAAABAgMEBQYA/8QAFQEBAQAAAAAAAAAAAAAAAAAABAb/xAAeEQAABAcAAAAAAAAAAAAAAAAAAQIEBjM1cXOxsv/dAAQAAf/aAAwDAQACEQMRAD8AviwMDC5TCxeW5bFyea5nNqQ5+dnZ9ZK9XPqxIEigghQBI40RVVUUBVUAAADzzzxGEhFi0KCLaq5yL6Mf/9k=")
				if err != nil {
					t.Fatal(err)
				}
				if tc.otherJPEG {
					encoded[15] = 73
				}
				copyData = *bytes.NewBuffer(encoded)
			}
			if tc.badCopy {
				copyData.Truncate(30)
			}
			posts := repository.NewPostRepository(db)
			post := &domain.Post{TelegramChannelID: 123, TelegramMessageID: 874, VKGroupID: 9,
				VKPostID: 399, Status: domain.StatusFailed, CreatedAt: time.Unix(1, 0)}
			if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE posts SET vk_post_id = 399 WHERE id = $1`, post.ID); err != nil {
				t.Fatal(err)
			}
			const sourcePhoto = "photo7_17"
			receipt := domain.CommentPhotoReceipt{Upload: domain.PhotoFingerprint{FileSHA256: fmt.Sprintf("%x", sha256.Sum256(prepared.Data))}}
			if tc.badUpload {
				receipt.Upload.FileSHA256 = fmt.Sprintf("%x", sha256.Sum256(sticker))
			}
			comments := repository.NewCommentRepository(db)
			row := &domain.Comment{PostID: post.ID, TelegramMessageID: 231, TelegramMediaThreadID: 874,
				Status: domain.StatusPending, CreatedAt: time.Unix(2, 0)}
			if err := comments.Create(ctx, row); err != nil {
				t.Fatal(err)
			}
			var commentID int64
			if err := db.QueryRowContext(ctx, `SELECT id FROM comments WHERE post_id = $1 AND telegram_message_id = 231`, post.ID).Scan(&commentID); err != nil {
				t.Fatal(err)
			}
			for _, save := range []func() error{
				func() error { return comments.BeginCommentMediaUpload(ctx, commentID, "231:0") },
				func() error { return comments.SaveCommentPhotoUpload(ctx, commentID, "231:0", sourcePhoto, receipt) },
				func() error { return comments.SaveAttachment(ctx, commentID, sourcePhoto) },
				func() error { return comments.SaveVKCommentIDs(ctx, commentID, []int64{400}) },
			} {
				if err := save(); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := openDB()
			commentRepo := repository.NewCommentRepository(reopened)
			log := &audioUploadLog{}
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			reads := 0
			http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host != "photo.userapi.com" {
					w.Header().Set("Content-Type", "application/json")
				}

				switch r.URL.Path {
				case "/method/wall.getComment":
					reads++
					if r.FormValue("comment_id") != "400" || r.FormValue("owner_id") != "-9" {
						t.Fatalf("read a different existing comment: %v", r.Form)
					}
					fmt.Fprintf(w, `{"response":{"items":[{"id":400,"post_id":399,"from_id":-9,"attachments":[{"type":"photo","photo":{"owner_id":%d,"id":27,"album_id":-8,"sizes":[{"url":"https://photo.userapi.com/copy","width":%d,"height":2}]}}]}]}}`, tc.owner, tc.width)
				case "/method/photos.getById":
					fmt.Fprint(w, `{"response":[]}`)
				case "/copy":
					w.Write(copyData.Bytes())
				default:
					t.Fatalf("unexpected VK request %s", r.URL.Path)
				}
			})
			limiter := ratelimiter.New(100)
			t.Cleanup(limiter.Stop)
			tg := &videoCommentDownload{file: source}
			svc := &MigrationService{tgClient: tg, vkClient: vk.NewClient(vk.StaticToken("fixture"), limiter, log),
				commentRepo: commentRepo, cfg: &config.Config{RetryMaxAttempts: 1}, log: log}

			err = svc.migrateComments(ctx, post, 399, true, false)

			if !errors.Is(err, tc.want) || reads != tc.wantReads || tg.calls != tc.wantDownloads {
				t.Fatalf("saved VK comment verification: error=%v, VK reads=%d, Telegram downloads=%d", err, reads, tg.calls)
			}
			stored, err := commentRepo.GetAllByPostID(ctx, post.ID)
			if err != nil || len(stored) != 1 {
				t.Fatalf("stored comment: %+v, error %v", stored, err)
			}
			item := stored[0]
			if (item.Status == domain.StatusCompleted) != (tc.want == nil) || item.VKPublicationPending ||
				len(item.VKCommentIDs) != 1 || item.VKCommentIDs[0] != 400 || item.VKAttachment != sourcePhoto {
				t.Fatalf("unexpected saved comment: %+v", item)
			}
			saved, err := commentRepo.CommentPhotoReceipts(ctx, commentID)
			if err != nil || saved[sourcePhoto].Upload != receipt.Upload || len(saved[sourcePhoto].FullSize) != 0 || saved[sourcePhoto].WhiteRasterV1 != nil {
				t.Fatalf("original fingerprints changed, error=%v", err)
			}
		})
	}
}
