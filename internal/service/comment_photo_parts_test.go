package service

import (
	"bytes"
	"context"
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

type ninePhotoSource struct {
	excludedPhotoSource
	jpeg []byte
	ids  []int
}

func (s *ninePhotoSource) VisitCommentAttachments(_ context.Context, _ int64, _, id, _ int, _ int64, visit func(func() (*telegram.DownloadedFile, error)) error) error {
	return visit(func() (*telegram.DownloadedFile, error) {
		s.ids = append(s.ids, id)
		if id == 2608 && s.data == nil {
			return nil, context.DeadlineExceeded
		}

		return &telegram.DownloadedFile{Type: "photo", FileName: fmt.Sprintf("%d.jpg", id), Data: s.jpeg}, nil
	})
}

func TestNinePhotoCommentPreservesOriginalParts(t *testing.T) {
	open := openIsolatedAuditDB(t)
	db := open()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	pair := domain.ChannelMapping{TelegramChannelID: 12, VKGroupID: 9}
	posts := repository.NewPostRepository(db)
	repo := repository.NewCommentRepository(db)
	post := &domain.Post{TelegramChannelID: 12, VKGroupID: 9, TelegramMessageID: 2579,
		Text: "пост", Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
	if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
		t.Fatal(err)
	}
	if err := posts.MarkCompleted(ctx, post.ID, 1287); err != nil {
		t.Fatal(err)
	}
	comment := &domain.Comment{PostID: post.ID, TelegramMessageID: 2603, TelegramMediaThreadID: 2579,
		TelegramAlbumIDs: []int{2603, 2604, 2605, 2606, 2607, 2608, 2609, 2610, 2611},
		Text:             "исходный текст", TelegramHeader: "Автор", Status: domain.StatusFailed, CreatedAt: time.Unix(2, 0)}
	if err := repo.Create(ctx, comment); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.GetAllByPostID(ctx, post.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("seed comment: %v %v", rows, err)
	}
	id := rows[0].ID
	for message := 2603; message <= 2607; message++ {
		slot := fmt.Sprintf("%d:0", message)
		if err := repo.BeginCommentMediaUpload(ctx, id, slot); err != nil {
			t.Fatal(err)
		}
		if err := repo.SaveCommentPhotoUpload(ctx, id, slot, fmt.Sprintf("photo-9_%d", message), domain.CommentPhotoReceipt{}); err != nil {
			t.Fatal(err)
		}
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewGray(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	tg := &ninePhotoSource{jpeg: jpg.Bytes()}
	type publication struct{ text, refs string }
	visible := make(map[int]publication)
	want := []string{"photo-9_2603,photo-9_2604", "photo-9_2605,photo-9_2606", "photo-9_2607",
		"photo-9_2609,photo-9_2610", "photo-9_2611"}
	var uploads []int
	var edits int
	rejected := false
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/method/photos.getWallUploadServer":
			fmt.Fprint(w, `{"response":{"upload_url":"https://photo.userapi.com/upload"}}`)
		case "/upload":
			f, h, err := r.FormFile("photo")
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
			msg, err := strconv.Atoi(strings.TrimSuffix(h.Filename, ".jpg"))
			if err != nil {
				t.Fatal(err)
			}
			uploads = append(uploads, msg)
			fmt.Fprint(w, `{"server":1,"photo":"[1]","hash":"fixture"}`)
		case "/method/photos.saveWallPhoto":
			fmt.Fprintf(w, `{"response":[{"owner_id":-9,"id":%d}]}`, uploads[len(uploads)-1])
		case "/method/photos.getById":
			fmt.Fprint(w, `{"response":[]}`)
		case "/method/wall.createComment":
			i := len(visible)
			if i == 3 && !rejected {
				rejected = true
				fmt.Fprint(w, `{"error":{"error_code":100,"error_msg":"temporary rejected fourth part"}}`)
				return
			}
			if i > 0 && r.FormValue("message") != "Автор" {
				t.Fatalf("unexpected continuation text %q", r.FormValue("message"))
			}
			if i >= len(want) || r.FormValue("attachments") != want[i] {
				t.Fatalf("part %d has attachments %q", i+1, r.FormValue("attachments"))
			}
			visible[90+i] = publication{r.FormValue("message"), r.FormValue("attachments")}
			fmt.Fprintf(w, `{"response":{"comment_id":%d}}`, 90+i)
		case "/method/wall.getComment":
			vkID, _ := strconv.Atoi(r.FormValue("comment_id"))
			part, ok := visible[vkID]
			if !ok {
				t.Fatalf("unexpected comment ID %d", vkID)
			}
			var attachments []string
			for _, ref := range strings.Split(part.refs, ",") {
				attachments = append(attachments, fmt.Sprintf(`{"type":"photo","photo":{"owner_id":-9,"id":%s}}`, strings.TrimPrefix(ref, "photo-9_")))
			}
			fmt.Fprintf(w, `{"response":{"items":[{"id":%d,"post_id":1287,"from_id":-9,"text":%q,"attachments":[%s]}]}}`, vkID, part.text, strings.Join(attachments, ","))
		case "/method/wall.editComment":
			edits++
			want := "photo-9_2607,photo-9_2608"
			if r.FormValue("comment_id") != "92" || r.FormValue("message") != "Автор" || r.FormValue("attachments") != want {
				t.Fatalf("unexpected edit: %q %q", r.FormValue("comment_id"), r.FormValue("attachments"))
			}
			visible[92] = publication{"Автор", want}
			fmt.Fprint(w, `{"error":{"error_code":10,"error_msg":"uncertain edit result"}}`)
		default:
			t.Fatalf("unexpected VK request %s", r.URL.Path)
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
	manage := func(restore bool) error {
		return newService().ManageCommentPhoto(ctx, pair, post.ID, 1287, id, 2579, "2608:0", "Telegram timeout", restore)
	}
	if err := manage(false); err != nil {
		t.Fatal(err)
	}

	if err := newService().migrateComments(ctx, post, 1287, false, false); err == nil || len(visible) != 3 {
		t.Fatalf("expected partial publication after explicit VK rejection: %v, parts=%d", err, len(visible))
	}
	rows, err = repo.GetAllByPostID(ctx, post.ID)
	if err != nil || len(rows) != 1 || rows[0].VKPublicationPending || !slices.Equal(rows[0].VKCommentIDs, []int64{90, 91, 92}) {
		t.Fatalf("unexpected saved prefix: %v %v", rows, err)
	}

	for range 2 {
		if err := newService().migrateComments(ctx, post, 1287, false, false); err != nil {
			t.Fatal(err)
		}
	}

	if len(visible) != 5 || visible[90].text != "Автор\nисходный текст" ||
		!slices.Equal(tg.ids, []int{2609, 2610, 2611}) || !slices.Equal(uploads, tg.ids) {
		t.Fatalf("published=%v downloads=%v uploads=%v", visible, tg.ids, uploads)
	}
	exclusion, err := repo.CommentPhotoExclusion(ctx, id)
	if err != nil || exclusion.Position != 5 || !slices.Equal(exclusion.Parts, []int{2, 2, 1, 2, 1}) {
		t.Fatalf("persisted layout: %+v, %v", exclusion, err)
	}

	if parent, known, completed, err := repo.FindCommentParent(ctx, post.ID, 2608); err != nil || !known || !completed || parent != 94 {
		t.Fatalf("reply mapping: %d %t %t %v", parent, known, completed, err)
	}

	tg.data = tg.jpeg
	if err := manage(true); err == nil {
		t.Fatal("expected uncertain edit result")
	}
	for range 2 {
		if err := manage(true); err != nil {
			t.Fatal(err)
		}
	}

	want[2] = "photo-9_2607,photo-9_2608"
	for i, refs := range want {
		if part := visible[90+i]; part.refs != refs {
			t.Fatalf("part %d changed: %q, want %q", i+1, part.refs, refs)
		}
	}

	rows, err = repo.GetAllByPostID(ctx, post.ID)
	if err != nil || len(rows) != 1 || !slices.Equal(rows[0].VKCommentIDs, []int64{90, 91, 92, 93, 94}) ||
		edits != 1 || !slices.Equal(uploads, []int{2609, 2610, 2611, 2608}) || !slices.Equal(tg.ids, uploads) {
		t.Fatalf("rows=%v err=%v edits=%d downloads=%v uploads=%v", rows, err, edits, tg.ids, uploads)
	}
}
