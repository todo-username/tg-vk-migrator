package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
)

type failingWallVideoCommit struct {
	*repository.MediaRepository
	fail bool
}

func (r *failingWallVideoCommit) FinishWallVideoRepair(ctx context.Context, id int64, previous, reservation, replacement string) error {
	if r.fail {
		r.fail = false

		return errors.New("test database write interrupted after wall edit")
	}

	return r.MediaRepository.FinishWallVideoRepair(ctx, id, previous, reservation, replacement)
}

func TestRepairWallVideoResumesOnIsolatedPostgres(t *testing.T) {
	for _, interruption := range []string{"lost edit response", "database unavailable", "adopt existing"} {
		t.Run(interruption, func(t *testing.T) {
			ctx := t.Context()
			db := openIsolatedAuditDB(t)()
			if err := repository.RunMigrations(db); err != nil {
				t.Fatal(err)
			}

			const postID = 90
			mapping := domain.ChannelMapping{TelegramChannelID: -8, VKGroupID: 9}
			posts := repository.NewPostRepository(db)
			media := repository.NewMediaRepository(db)
			post := &domain.Post{TelegramChannelID: mapping.TelegramChannelID, TelegramMessageID: 20,
				VKGroupID: mapping.VKGroupID, Carousel: true, MediaCount: 3, CreatedAt: time.Unix(1, 0), Status: domain.StatusPending}
			sources := []*domain.Media{
				{TelegramFileID: "a", TelegramMessageID: 20, TelegramFileType: "photo", Status: domain.StatusPending},
				{TelegramFileID: "b", TelegramMessageID: 21, TelegramFileType: "video", Status: domain.StatusPending},
				{TelegramFileID: "c", TelegramMessageID: 22, TelegramFileType: "video", Status: domain.StatusPending},
			}
			if err := posts.CreateWithMedia(ctx, post, sources); err != nil {
				t.Fatal(err)
			}

			rows, err := media.GetByPostID(ctx, post.ID)
			if err != nil || len(rows) != len(sources) {
				t.Fatalf("seeded media: %v, %v", rows, err)
			}
			for i, ref := range []string{"33_6", "-9_42_oldkey", "-9_7"} {
				if err := media.MarkUploaded(ctx, rows[i].ID, sources[i].TelegramFileType, ref); err != nil {
					t.Fatal(err)
				}
			}
			if err := posts.MarkCompleted(ctx, post.ID, postID); err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(t.TempDir(), "replacement.mp4")
			if err := os.WriteFile(path, uploadVideoFixture(t), 0600); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var writes []string
			current := 42
			if interruption == "adopt existing" {
				current = 43
			}

			log := &audioUploadLog{}
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()

				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/method/wall.getById":
					fmt.Fprintf(w, `{"response":{"items":[{"owner_id":-9,"id":90,"can_edit":1,"text":"VK caption","attachments":[{"type":"photo","photo":{"owner_id":33,"id":6}},{"type":"video","video":{"owner_id":-9,"id":%d}},{"type":"video","video":{"owner_id":-9,"id":7}}]}]}}`, current)
				case "/method/video.get":
					switch r.FormValue("videos") {
					case "-9_42_oldkey":
						fmt.Fprint(w, `{"response":{"items":[{"owner_id":-9,"id":42,"is_deleted":1}]}}`)
					case "-9_43", "-9_43_newkey":
						fmt.Fprint(w, `{"response":{"items":[{"owner_id":-9,"id":43,"player":"https://vk.example/player","access_key":"newkey"}]}}`)
					default:
						t.Error("unexpected video identity")
						w.WriteHeader(http.StatusBadRequest)
					}
				case "/method/video.save":
					writes = append(writes, "reserve")
					fmt.Fprint(w, `{"response":{"upload_url":"https://api.vk.com/video-bytes","owner_id":-9,"video_id":43,"access_key":"newkey"}}`)
				case "/video-bytes":
					writes = append(writes, "transfer")
					fmt.Fprint(w, `{"video_id":43}`)
				case "/method/wall.edit":
					writes = append(writes, "edit")
					if r.FormValue("post_id") != strconv.Itoa(postID) || r.FormValue("message") != "VK caption" ||
						r.FormValue("primary_attachments_mode") != "carousel" || r.FormValue("attachments") != "photo33_6,video-9_43_newkey,video-9_7" {
						t.Error("wall edit changed the publication, caption, mode or sibling attachments")
					}

					current = 43
					if interruption == "lost edit response" {
						fmt.Fprint(w, `{"error":{"error_code":10}}`)

						return
					}

					fmt.Fprint(w, `{"response":{"post_id":90}}`)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			repo := &failingWallVideoCommit{MediaRepository: media, fail: interruption == "database unavailable"}
			newService := func() *MigrationService {
				return &MigrationService{vkClient: client, mediaRepo: repo, postRepo: posts, commentRepo: repository.NewCommentRepository(db),
					cfg: &config.Config{MaxFileSizeMB: 10}, log: log}
			}
			request := WallVideoRepair{PostMessage: 20, MediaMessage: 21, MediaID: rows[1].ID, PostID: postID,
				WallVideo: "video-9_42", LocalFile: path}
			if interruption == "adopt existing" {
				request.Adopt, request.WallVideo, request.LocalFile = true, "video-9_43", ""
			}

			first := newService().RepairWallVideo(ctx, mapping, request)
			intermediate, readErr := media.GetByPostID(ctx, post.ID)
			second := newService().RepairWallVideo(ctx, mapping, request)
			third := newService().RepairWallVideo(ctx, mapping, request)
			final, finalErr := media.GetByPostID(ctx, post.ID)

			mu.Lock()
			defer mu.Unlock()
			if interruption != "adopt existing" {
				if first == nil || readErr != nil || !intermediate[1].VKUploadPending ||
					intermediate[1].VKAttachmentID != "-9_42_oldkey" || intermediate[1].VKVideoReservation != "-9_43_newkey" ||
					!slices.Equal(writes, []string{"reserve", "transfer", "edit"}) {
					t.Fatalf("recovery lost its reservation or repeated an external write: first=%v read=%v writes=%v", first, readErr, writes)
				}
			} else if first != nil || len(writes) != 0 {
				t.Fatalf("adoption requested an external write: %v, %v", first, writes)
			}
			if second != nil || third != nil || finalErr != nil || final[1].VKAttachmentID != "-9_43_newkey" ||
				final[1].VKUploadPending || final[1].VKVideoReservation != "" || final[0].VKAttachmentID != "33_6" || final[2].VKAttachmentID != "-9_7" {
				t.Fatalf("unexpected result on resume: %v, %v, %v", second, third, finalErr)
			}
		})
	}
}

func TestWallVideoConfirmationIsBoundToStoredReceipt(t *testing.T) {
	ctx := t.Context()
	open := openIsolatedAuditDB(t)
	db := open()
	if err := repository.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	posts := repository.NewPostRepository(db)
	media := repository.NewMediaRepository(db)
	post := &domain.Post{TelegramChannelID: -8, TelegramMessageID: 20, VKGroupID: 9,
		MediaCount: 2, CreatedAt: time.Unix(1, 0), Status: domain.StatusPending}
	if err := posts.CreateWithMedia(ctx, post, []*domain.Media{
		{TelegramFileID: "a", TelegramMessageID: 20, TelegramFileType: "video", Status: domain.StatusPending},
		{TelegramFileID: "b", TelegramMessageID: 21, TelegramFileType: "video", Status: domain.StatusPending},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := media.GetByPostID(ctx, post.ID)
	if err != nil || len(rows) != 2 {
		t.Fatalf("seeded media: %v, %v", rows, err)
	}
	const receipt = "-9_42_fixture"
	for _, row := range rows {
		if err := media.MarkUploaded(ctx, row.ID, "video", receipt); err != nil {
			t.Fatal(err)
		}
	}
	got, err := media.WallVideoConfirmationTarget(ctx, post.ID, rows[0].ID)
	if err != nil || got != receipt {
		t.Fatalf("unexpected confirmation target: %q, %v", got, err)
	}
	if err := media.ConfirmWallVideoPlayback(ctx, post.ID+1, rows[0].ID, receipt); err == nil {
		t.Fatal("confirmation accepted a different post")
	}
	if err := media.ConfirmWallVideoPlayback(ctx, post.ID, rows[0].ID, "-9_42_stale"); err == nil {
		t.Fatal("confirmation accepted a different access key")
	}

	err = media.ConfirmWallVideoPlayback(ctx, post.ID, rows[0].ID, receipt)

	if err != nil {
		t.Fatal(err)
	}
	reopened := repository.NewMediaRepository(open())
	saved, err := reopened.GetByPostID(ctx, post.ID)
	if err != nil || len(saved) != 2 || !saved[0].VKPlaybackConfirmed || saved[1].VKPlaybackConfirmed ||
		saved[0].VKAttachmentID != receipt || saved[0].VKUploadPending || saved[0].VKVideoReservation != "" {
		t.Fatalf("confirmation not persisted for exactly one unchanged receipt: %v, %v", saved, err)
	}

	if err := reopened.MarkUploaded(ctx, rows[0].ID, "video", "-9_42_rotated"); err != nil {
		t.Fatal(err)
	}
	if err := reopened.MarkUploaded(ctx, rows[0].ID, "video", receipt); err != nil {
		t.Fatal(err)
	}
	saved, err = reopened.GetByPostID(ctx, post.ID)
	if err != nil || len(saved) != 2 || saved[0].VKPlaybackConfirmed {
		t.Fatalf("old confirmation survived a new upload: %v, %v", saved, err)
	}
}
