package service

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"slices"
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

type excludedPhotoSource struct {
	MockTGClient
	data  []byte
	calls int
}

func (s *excludedPhotoSource) CommentPhotoID(_ context.Context, _ int64, _, id, index int) (int64, error) {
	if id != 2608 || index != 0 {
		return 0, fmt.Errorf("not the photo")
	}

	return 42, nil
}

func (s *excludedPhotoSource) VisitCommentAttachments(_ context.Context, _ int64, _, id, _ int, _ int64, visit func(func() (*telegram.DownloadedFile, error)) error) error {
	return visit(func() (*telegram.DownloadedFile, error) {
		s.calls++
		if id != 2608 || s.data == nil {
			return nil, context.DeadlineExceeded
		}

		return &telegram.DownloadedFile{Type: "photo", FileName: "photo.jpg", Data: s.data}, nil
	})
}

type excludedPhotoVK struct{ *vk.Client }

func (v excludedPhotoVK) PrepareCommentVideos(_ context.Context, attachments []string) ([]string, error) {
	return attachments, nil
}

func (v excludedPhotoVK) CheckCommentVideos(_ context.Context, attachments, _ []string) ([]string, error) {
	return attachments, nil
}

func TestCommentPhotoExclusionAndRestore(t *testing.T) {
	for _, mode := range []string{"text", "mixed", "empty", "dependent", "partial", "upload pending", "publication pending", "full part"} {
		t.Run(mode, func(t *testing.T) {
			open := openIsolatedAuditDB(t)
			db := open()
			if err := repository.RunMigrations(db); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			posts := repository.NewPostRepository(db)
			repo := repository.NewCommentRepository(db)
			pair := domain.ChannelMapping{TelegramChannelID: 12, VKGroupID: 9}
			post := &domain.Post{TelegramChannelID: 12, VKGroupID: 9, TelegramMessageID: 2579,
				Text: "пост", Status: domain.StatusPending, CreatedAt: time.Unix(1, 0)}
			if err := posts.CreateWithMedia(ctx, post, nil); err != nil {
				t.Fatal(err)
			}
			if err := posts.MarkCompleted(ctx, post.ID, 1287); err != nil {
				t.Fatal(err)
			}
			comment := &domain.Comment{PostID: post.ID, TelegramMessageID: 2608, TelegramMediaThreadID: 2579,
				TelegramHeader: "Автор", Status: domain.StatusPending, CreatedAt: time.Unix(2, 0)}
			mixed := mode == "mixed" || mode == "full part"
			if mode == "text" || mixed {
				comment.Text = "исходный текст"
			}
			if mixed {
				comment.TelegramAlbumIDs = []int{2608, 2609}
				if mode == "full part" {
					comment.TelegramAlbumIDs = append(comment.TelegramAlbumIDs, 2610)
				}
			}
			if err := repo.Create(ctx, comment); err != nil {
				t.Fatal(err)
			}
			items, err := repo.GetAllByPostID(ctx, post.ID)
			if err != nil || len(items) != 1 {
				t.Fatalf("seed comment: %v %v", items, err)
			}
			id := items[0].ID
			if mixed {
				if err := repo.BeginCommentMediaUpload(ctx, id, "2609:0"); err != nil {
					t.Fatal(err)
				}
				if err := repo.SaveCommentMediaUpload(ctx, id, "2609:0", "video-9_7"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "full part" {
				if err := repo.BeginCommentMediaUpload(ctx, id, "2610:0"); err != nil {
					t.Fatal(err)
				}
				if err := repo.SaveCommentMediaUpload(ctx, id, "2610:0", "photo-9_19"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "upload pending" {
				if err := repo.BeginCommentMediaUpload(ctx, id, "2608:0"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "publication pending" {
				if err := repo.BeginCommentPublication(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "partial" {
				if err := repo.SaveVKCommentIDs(ctx, id, []int64{99}); err != nil {
					t.Fatal(err)
				}
			}
			tg := &excludedPhotoSource{}
			creates, edits, uploads := 0, 0, 0
			var text, refs string
			oldTransport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = oldTransport })
			http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/method/photos.getWallUploadServer":
					fmt.Fprint(w, `{"response":{"upload_url":"https://photo.userapi.com/upload"}}`)
				case "/upload":
					uploads++
					fmt.Fprint(w, `{"server":1,"photo":"[1]","hash":"fixture"}`)
				case "/method/photos.saveWallPhoto":
					fmt.Fprint(w, `{"response":[{"owner_id":-9,"id":18}]}`)
				case "/method/photos.getById":
					fmt.Fprint(w, `{"response":[]}`)
				case "/method/wall.createComment":
					if r.FormValue("message") == "ответ" {
						if r.FormValue("reply_to_comment") != "99" {
							t.Fatal("dependent comment lost its native reply")
						}
						creates++
						fmt.Fprint(w, `{"response":{"comment_id":100}}`)
						return
					}
					creates++
					text, refs = r.FormValue("message"), r.FormValue("attachments")
					if r.FormValue("post_id") != "1287" || r.FormValue("owner_id") != "-9" || text == "" && refs == "" {
						t.Fatal("invalid comment publication")
					}
					fmt.Fprint(w, `{"response":{"comment_id":99}}`)
				case "/method/wall.getComment":
					if r.FormValue("comment_id") == "100" {
						fmt.Fprint(w, `{"response":{"items":[{"id":100,"post_id":1287,"from_id":-9,"text":"ответ","reply_to_comment":99}]}}`)
						return
					}
					var attachments []string
					for _, ref := range strings.Split(refs, ",") {
						switch ref {
						case "":
						case "photo-9_18":
							attachments = append(attachments, `{"type":"photo","photo":{"owner_id":-9,"id":18}}`)
						case "photo-9_19":
							attachments = append(attachments, `{"type":"photo","photo":{"owner_id":-9,"id":19}}`)
						case "video-9_7":
							attachments = append(attachments, `{"type":"video","video":{"owner_id":-9,"id":7}}`)
						default:
							t.Fatalf("unexpected attachment %q", ref)
						}
					}
					fmt.Fprintf(w, `{"response":{"items":[{"id":99,"post_id":1287,"from_id":-9,"text":%q,"attachments":[%s]}]}}`, text, strings.Join(attachments, ","))
				case "/method/wall.editComment":
					edits++
					if r.FormValue("comment_id") != "99" || r.FormValue("message") != text {
						t.Fatal("edit changed comment identity or text")
					}
					refs = r.FormValue("attachments")
					fmt.Fprint(w, `{"error":{"error_code":10,"error_msg":"uncertain edit result"}}`)
				default:
					t.Fatalf("unexpected VK request %s", r.URL.Path)
				}
			})
			limiter := ratelimiter.New(100)
			t.Cleanup(limiter.Stop)
			client := excludedPhotoVK{vk.NewClient(vk.StaticToken("fixture"), limiter, nopLogger{})}
			newService := func() *MigrationService {
				pool := open()

				return &MigrationService{tgClient: tg, vkClient: client, mediaRepo: repository.NewMediaRepository(pool),
					postRepo: repository.NewPostRepository(pool), commentRepo: repository.NewCommentRepository(pool),
					cfg: &config.Config{RetryMaxAttempts: 1}, log: nopLogger{}}
			}
			manage := func(restore bool) error {
				return newService().ManageCommentPhoto(ctx, pair, post.ID, 1287, id, 2579, "2608:0", "Telegram timeout", restore)
			}
			migrate := func() error { return newService().migrateComments(ctx, post, 1287, false, false) }
			err = manage(false)

			if mode == "partial" || mode == "upload pending" || mode == "publication pending" {
				if err == nil || creates != 0 || edits != 0 {
					t.Fatalf("partial exclusion allowed: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "full part" {
				// Квитанция прежней версии хранит уплотнённый список без границ частей.
				if err := repo.SaveAttachment(ctx, id, "video-9_7,photo-9_19"); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `UPDATE comments SET vk_media_uploads =
					jsonb_set(vk_media_uploads, '{excluded_photo,position}', '0') WHERE id = $1`, id); err != nil {
					t.Fatal(err)
				}
			}

			if err := migrate(); err != nil || tg.calls != 0 {
				t.Fatalf("approved photo must not download: %v, downloads=%d", err, tg.calls)
			}
			empty := mode == "empty" || mode == "dependent"
			if empty && creates != 0 || !empty && (creates != 1 || text != "Автор\nисходный текст") {
				t.Fatalf("publication changed content: creates=%d text=%q", creates, text)
			}
			if mode == "dependent" {
				if err := repo.Create(ctx, &domain.Comment{PostID: post.ID, TelegramMessageID: 2610, TelegramReplyToID: 2608,
					Text: "ответ", Status: domain.StatusPending, CreatedAt: time.Unix(3, 0)}); err != nil {
					t.Fatal(err)
				}
				if err := migrate(); err == nil || !strings.Contains(err.Error(), "waiting for parent") || creates != 0 {
					t.Fatalf("native reply was silently flattened: %v", err)
				}
			}
			var jpg bytes.Buffer
			if err := jpeg.Encode(&jpg, image.NewGray(image.Rect(0, 0, 2, 2)), nil); err != nil {
				t.Fatal(err)
			}
			tg.data = jpg.Bytes()
			if mode == "full part" {
				if err := manage(true); err == nil || !strings.Contains(err.Error(), "repartition") || uploads != 0 || edits != 0 {
					t.Fatalf("full VK part should block restoration: %v", err)
				}
				return
			}

			if empty {
				if err := manage(true); err != nil {
					t.Fatal(err)
				}
				if err := migrate(); err != nil {
					t.Fatal(err)
				}
			} else if err := manage(true); err == nil {
				t.Fatal("expected uncertain edit result")
			}
			if mode == "text" {
				original := text
				text = "ручная правка"
				if err := manage(true); err == nil || !strings.Contains(err.Error(), "text or reply changed") || edits != 1 {
					t.Fatalf("changed text accepted after uncertain edit: %v", err)
				}
				text = original
			}

			for range 2 {
				if err := manage(true); err != nil {
					t.Fatal(err)
				}
			}
			want := []string{"photo-9_18"}
			if mode == "mixed" {
				want = append(want, "video-9_7")
			}
			wantCreates := 1
			if mode == "dependent" {
				wantCreates++
			}
			if !slices.Equal(strings.Split(refs, ","), want) || creates != wantCreates || uploads != 1 || tg.calls != 1 ||
				empty && edits != 0 || !empty && edits != 1 {
				t.Fatalf("creates=%d uploads=%d downloads=%d edits=%d refs=%q", creates, uploads, tg.calls, edits, refs)
			}
		})
	}
}
