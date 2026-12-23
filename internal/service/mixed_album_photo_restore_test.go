package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestMixedAlbumPhotoExclusionAndRestartRecovery(t *testing.T) {
	open := openIsolatedAuditDB(t)
	db := open()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	pair := domain.ChannelMapping{TelegramChannelID: 12, VKGroupID: 9}
	posts := repository.NewPostRepository(db)
	mediaRepo := repository.NewMediaRepository(db)
	post := &domain.Post{TelegramChannelID: 12, VKGroupID: 9, TelegramMessageID: 3001, MediaCount: 10,
		GroupedID: 42, Carousel: true, Text: "Исходная подпись", Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
	kinds := []string{"photo", "photo", "photo", "video", "photo", "photo", "video", "photo", "photo", "photo"}
	var inputs []*domain.Media
	var full []string
	for i, kind := range kinds {
		id := 3001 + i
		inputs = append(inputs, &domain.Media{TelegramFileID: strconv.Itoa(id), TelegramMessageID: id,
			TelegramFileType: kind, Status: domain.StatusPending})
		full = append(full, fmt.Sprintf("%s-9_%d", kind, id))
	}
	without := slices.Delete(slices.Clone(full), 7, 8)
	if err := posts.CreateWithMedia(ctx, post, inputs); err != nil {
		t.Fatal(err)
	}
	rows, err := mediaRepo.GetByPostID(ctx, post.ID)
	if err != nil || len(rows) != len(kinds) {
		t.Fatalf("seed album: %v %v", rows, err)
	}
	approve := func(i int) error {
		return mediaRepo.ExcludeAlbumPhoto(ctx, post.ID, rows[i].ID, 3001, 3001+i, "Telegram timeout")
	}
	update := func(query string, id int64) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := approve(3); err == nil {
		t.Fatal("video exclusion approved")
	}
	update("UPDATE media SET vk_upload_pending = true WHERE id = $1", rows[6].ID)
	if err := approve(7); err == nil {
		t.Fatal("exclusion approved with uncertain video upload")
	}
	update("UPDATE media SET vk_upload_pending = false WHERE id = $1", rows[6].ID)
	update("UPDATE posts SET vk_publication_pending = true WHERE id = $1", post.ID)
	if err := approve(7); err == nil {
		t.Fatal("exclusion approved with uncertain publication")
	}
	update("UPDATE posts SET vk_publication_pending = false WHERE id = $1", post.ID)
	for i, row := range rows[:7] {
		if err := mediaRepo.MarkUploaded(ctx, row.ID, kinds[i], fmt.Sprintf("-9_%d", row.TelegramMessageID)); err != nil {
			t.Fatal(err)
		}
	}
	if err := approve(7); err != nil {
		t.Fatalf("approve mixed album: %v", err)
	}
	if err := approve(7); err != nil {
		t.Fatalf("repeat approval: %v", err)
	}
	if err := approve(8); err == nil {
		t.Fatal("second active exclusion approved")
	}
	if err := posts.MarkProcessing(ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewGray(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	var downloads, uploads []int
	tg := &MockTGClient{PostMediaDownloaderFunc: func(_ int64, ids []int) func(context.Context, int, int, int64) (*telegram.DownloadedFile, error) {
		if slices.ContainsFunc(ids, func(id int) bool { return id < 3008 }) {
			t.Fatalf("saved media in download batch: %v", ids)
		}
		return func(_ context.Context, id, _ int, _ int64) (*telegram.DownloadedFile, error) {
			downloads = append(downloads, id)
			return &telegram.DownloadedFile{Data: jpg.Bytes(), FileName: fmt.Sprintf("%d.jpg", id), Type: "photo"}, nil
		}
	}}
	var visible []string
	var creates, edits int
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/method/photos.getWallUploadServer":
			fmt.Fprint(w, `{"response":{"upload_url":"https://upload.fixture/upload"}}`)
		case "/upload":
			f, h, err := r.FormFile("photo")
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
			id, err := strconv.Atoi(strings.TrimSuffix(h.Filename, ".jpg"))
			if err != nil {
				t.Fatal(err)
			}
			uploads = append(uploads, id)
			fmt.Fprint(w, `{"server":1,"photo":"[1]","hash":"fixture"}`)
		case "/method/photos.saveWallPhoto":
			fmt.Fprintf(w, `{"response":[{"owner_id":-9,"id":%d}]}`, uploads[len(uploads)-1])
		case "/method/video.get":
			id, err := strconv.Atoi(strings.TrimPrefix(r.FormValue("videos"), "-9_"))
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(w, `{"response":{"items":[{"owner_id":-9,"id":%d,"player":"https://vk.example/player"}]}}`, id)
		case "/method/wall.post":
			creates++
			visible = strings.Split(r.FormValue("attachments"), ",")
			if r.FormValue("message") != post.Text || !slices.Equal(visible, without) {
				t.Fatalf("unexpected publication: %v", visible)
			}
			fmt.Fprint(w, `{"response":{"post_id":99}}`)
		case "/method/wall.getById":
			var attachments []string
			for _, ref := range visible {
				kind, id := "photo", strings.TrimPrefix(ref, "photo-9_")
				if strings.HasPrefix(ref, "video") {
					kind, id = "video", strings.TrimPrefix(ref, "video-9_")
				}
				attachments = append(attachments, fmt.Sprintf(`{"type":%q,%q:{"owner_id":-9,"id":%s,"access_key":"key"}}`, kind, kind, id))
			}
			fmt.Fprintf(w, `{"response":{"items":[{"id":99,"owner_id":-9,"text":%q,"attachments":[%s]}]}}`, post.Text, strings.Join(attachments, ","))
		case "/method/wall.edit":
			edits++
			want := slices.Clone(full)
			for i := range want {
				if i != 7 {
					want[i] += "_key"
				}
			}
			if r.FormValue("post_id") != "99" || r.FormValue("owner_id") != "-9" || r.FormValue("message") != post.Text ||
				r.FormValue("primary_attachments_mode") != "carousel" || r.FormValue("attachments") != strings.Join(want, ",") {
				t.Fatalf("unexpected wall edit: %q", r.FormValue("attachments"))
			}
			visible = slices.Clone(full)
			fmt.Fprint(w, `{"error":{"error_code":10,"error_msg":"response lost"}}`)
		default:
			t.Fatalf("unexpected external request %s", r.URL)
		}
	})
	limiter := ratelimiter.New(100)
	t.Cleanup(limiter.Stop)
	client := vk.NewClient(vk.StaticToken("fixture"), limiter, nopLogger{})
	newService := func() *MigrationService {
		pool := open()
		return &MigrationService{tgClient: tg, vkClient: client, mediaRepo: repository.NewMediaRepository(pool),
			postRepo: repository.NewPostRepository(pool), commentRepo: repository.NewCommentRepository(pool),
			cfg: &config.Config{RetryMaxAttempts: 1}, log: nopLogger{}}
	}

	vkID, edit, err := newService().publishPost(ctx, post)

	if err != nil || vkID != 99 || creates != 1 {
		t.Fatalf("publish mixed album: %d %v", vkID, err)
	}
	if err := posts.MarkPublished(ctx, post.ID, vkID, edit); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, vkID); err != nil {
		t.Fatal(err)
	}
	if ids, err := newService().commentMessageIDs(ctx, post); err != nil || len(ids) != 10 || ids[7] != 3008 {
		t.Fatalf("original reply positions changed: %v %v", ids, err)
	}
	if linked, err := posts.FindPublishedVKPost(ctx, pair, 3008); err != nil || linked != 99 {
		t.Fatalf("excluded message lost post mapping: %d %v", linked, err)
	}
	if err := newService().RestoreAlbumPhoto(ctx, pair, 3001, rows[7].ID, 98); err == nil {
		t.Fatal("wrong VK post accepted")
	}
	update("UPDATE media SET vk_upload_pending = true WHERE id = $1", rows[7].ID)
	if err := newService().RestoreAlbumPhoto(ctx, pair, 3001, rows[7].ID, 99); err == nil || len(uploads) != 2 {
		t.Fatalf("uncertain photo upload was retried: %v", err)
	}
	update("UPDATE media SET vk_upload_pending = false WHERE id = $1", rows[7].ID)

	visible[3], visible[5] = visible[5], visible[3]
	if err := newService().RestoreAlbumPhoto(ctx, pair, 3001, rows[7].ID, 99); !errors.Is(err, vk.ErrLinkRepairConflict) || len(uploads) != 2 {
		t.Fatalf("diverged wall should block before upload: %v", err)
	}
	visible = slices.Clone(without)
	if err := newService().RestoreAlbumPhoto(ctx, pair, 3001, rows[7].ID, 99); err == nil {
		t.Fatal("expected uncertain edit result")
	}
	visible[6] = "video-9_12345"
	if err := newService().RestoreAlbumPhoto(ctx, pair, 3001, rows[7].ID, 99); !errors.Is(err, vk.ErrLinkRepairConflict) || len(uploads) != 3 || edits != 1 {
		t.Fatalf("different video was accepted or overwritten after uncertain edit: %v", err)
	}
	visible = slices.Clone(full)

	for range 2 {
		if err := newService().RestoreAlbumPhoto(ctx, pair, 3001, rows[7].ID, 99); err != nil {
			t.Fatal(err)
		}
	}
	if creates != 1 || edits != 1 || !slices.Equal(downloads, []int{3009, 3010, 3008}) ||
		!slices.Equal(uploads, downloads) || !slices.Equal(visible, full) {
		t.Fatalf("creates=%d edits=%d downloads=%v uploads=%v order=%v", creates, edits, downloads, uploads, visible)
	}
}
