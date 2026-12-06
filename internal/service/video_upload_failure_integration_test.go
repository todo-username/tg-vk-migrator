package service

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestCommentVideoUploadFailuresOnIsolatedPostgres(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dropReply bool
	}{
		{name: "accepted_file_lost_response", dropReply: true},
		{name: "empty_json_without_confirmed_file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			openDB := openIsolatedAuditDB(t)
			db := openDB()
			if err := repository.RunMigrations(db); err != nil {
				t.Fatal(err)
			}
			const attachment = "video-9_43_fixture_key"
			const slot = "38:0"
			post := &domain.Post{TelegramChannelID: 8, TelegramMessageID: 40, VKGroupID: 9, VKPostID: 469,
				CreatedAt: time.Unix(1, 0), Status: domain.StatusCompleted}
			if err := repository.NewPostRepository(db).CreateWithMedia(ctx, post, nil); err != nil {
				t.Fatal(err)
			}
			repo := repository.NewCommentRepository(db)
			audioOnly := false
			if err := repo.Create(ctx, &domain.Comment{PostID: post.ID, TelegramMessageID: 38, TelegramMediaThreadID: 40,
				CreatedAt: time.Unix(2, 0), Status: domain.StatusPending, Text: "Подпись", TelegramAudioOnly: &audioOnly}); err != nil {
				t.Fatal(err)
			}
			file := telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: "fixture.mp4", Data: []byte("неизменяемые байты")}
			downloader := &videoCommentDownload{file: file}
			log := &audioUploadLog{}
			var mu sync.Mutex
			var calls []string
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls = append(calls, r.URL.Path)
				mu.Unlock()
				switch r.URL.Path {
				case "/method/video.save":
					if r.Method != http.MethodPost || r.FormValue("group_id") != "9" || r.FormValue("wallpost") != "0" {
						t.Error("ожидался video.save с wallpost=0 для тестовой группы")
					}
					publicationJSON(t, w, map[string]any{"response": map[string]any{
						"upload_url": "https://api.vk.com/video-upload", "owner_id": -9, "video_id": 43, "access_key": "fixture_key",
					}})
				case "/video-upload":
					part, header, err := r.FormFile("video_file")
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					body, err := io.ReadAll(part)
					_ = part.Close()
					if err != nil || r.Method != http.MethodPost || header.Filename != file.FileName || !bytes.Equal(body, file.Data) {
						t.Error("сервер не получил исходный multipart-файл целиком")
					}
					if tc.dropReply {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
						return
					}
					publicationJSON(t, w, map[string]any{})
				case "/method/video.get":
					if r.FormValue("videos") != "-9_43_fixture_key" {
						t.Error("проверен другой объект вместо зарезервированного video.save")
					}
					publicationJSON(t, w, map[string]any{"response": map[string]any{
						"items": []map[string]any{{"owner_id": -9, "id": 43, "type": "video"}},
					}})
				case "/method/wall.createComment":
					if r.FormValue("attachments") != attachment || r.FormValue("post_id") != "469" || r.FormValue("guid") == "" {
						t.Error("неожиданный план публикации")
					}
					publicationJSON(t, w, map[string]any{"error": map[string]any{"error_code": 15}})
				default:
					t.Errorf("неожиданный запрос %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			type savedState struct {
				slot       string
				attachment string
				status     string
				pending    bool
				ids        string
			}
			readState := func(db *sql.DB) savedState {
				t.Helper()
				var s savedState
				var raw string
				err := db.QueryRowContext(ctx, `
					SELECT vk_media_uploads::text, vk_attachment, status, vk_publication_pending, vk_comment_ids::text
					FROM comments WHERE post_id = $1 AND telegram_message_id = 38`, post.ID).
					Scan(&raw, &s.attachment, &s.status, &s.pending, &s.ids)
				if err != nil {
					t.Fatal(err)
				}
				var slots map[string]json.RawMessage
				if err := json.Unmarshal([]byte(raw), &slots); err != nil {
					t.Fatal(err)
				}
				s.slot = string(slots[slot])
				return s
			}
			service := &MigrationService{tgClient: downloader, commentRepo: repo,
				cfg: &config.Config{RetryMaxAttempts: 3}, log: log, vkClient: client}

			firstErr := service.migrateComments(ctx, post, post.VKPostID, false, false)
			first := readState(db)
			var restartErr error
			var restarted savedState
			if tc.dropReply {
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db = openDB()
				service = &MigrationService{tgClient: downloader, commentRepo: repository.NewCommentRepository(db),
					cfg: &config.Config{RetryMaxAttempts: 3}, log: log,
					vkClient: vk.NewClient(vk.StaticToken("fixture-token"), ratelimiter.New(100), log)}
				restartErr = service.migrateComments(ctx, post, post.VKPostID, false, false)
				restarted = readState(db)
			}

			mu.Lock()
			requests := slices.Clone(calls)
			mu.Unlock()
			t.Logf("first error=%v, persisted=%+v, requests=%v, downloads=%d", firstErr, first, requests, downloader.calls)
			if tc.dropReply {
				t.Logf("restart error=%v, persisted=%+v", restartErr, restarted)
				want := savedState{slot: "null", status: domain.StatusPending, ids: "[]"}
				if !errors.Is(firstErr, repository.ErrVKUploadPending) || !errors.Is(restartErr, repository.ErrVKUploadPending) ||
					first != want || restarted != want || downloader.calls != 1 ||
					!slices.Equal(requests, []string{"/method/video.save", "/video-upload"}) {
					t.Fatal("обрыв после приёма файла должен оставить неопределённый слот без слепого повтора")
				}
			} else {
				wantCalls := []string{"/method/video.save", "/video-upload", "/method/video.get", "/method/wall.createComment"}
				if !errors.Is(firstErr, api.ErrAccess) || first.slot != `"`+attachment+`"` || first.attachment != attachment ||
					first.status != domain.StatusPending || first.pending || first.ids != "[]" || downloader.calls != 1 ||
					!slices.Equal(requests, wantCalls) {
					t.Fatal("пустой ответ должен воспроизвести сохранение ссылки и попытку публикации с явным отказом стенда")
				}
			}
		})
	}
}
