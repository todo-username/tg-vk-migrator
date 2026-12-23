package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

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
		confirmed bool
	}{
		{name: "accepted_file_lost_response", dropReply: true},
		{name: "empty_json_without_confirmed_file"},
		{name: "confirmed_by_video_id", confirmed: true},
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
			const commentID = 420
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
			file := telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: "fixture.mp4", Data: uploadVideoFixture(t)}
			downloader := &videoCommentDownload{file: file}
			log := &audioUploadLog{}
			var mu sync.Mutex
			var calls []string
			uploadDB := db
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
					var reservation string
					err := uploadDB.QueryRowContext(r.Context(), `
						SELECT vk_media_uploads->$2::text->>'video' FROM comments
						WHERE post_id = $1 AND telegram_message_id = 38`, post.ID, slot).Scan(&reservation)
					if err != nil || reservation != "-9_43_fixture_key" {
						t.Errorf("до multipart не сохранена квитанция video.save: %v", err)
					}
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
					if tc.confirmed {
						publicationJSON(t, w, map[string]int{"video_id": 43})
					} else {
						publicationJSON(t, w, map[string]any{})
					}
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
					publicationJSON(t, w, map[string]any{"response": map[string]int{"comment_id": commentID}})
				case "/method/wall.getComment":
					publicationJSON(t, w, map[string]any{"response": map[string]any{"items": []map[string]any{{
						"id": commentID, "post_id": post.VKPostID, "text": "Подпись", "attachments": publicationAttachments(t, attachment),
					}}}})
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
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openDB()
			service = &MigrationService{tgClient: downloader, commentRepo: repository.NewCommentRepository(db),
				cfg: &config.Config{RetryMaxAttempts: 3}, log: log,
				vkClient: vk.NewClient(vk.StaticToken("fixture-token"), ratelimiter.New(100), log)}
			restartErr = service.migrateComments(ctx, post, post.VKPostID, false, false)
			restarted = readState(db)

			mu.Lock()
			requests := slices.Clone(calls)
			mu.Unlock()
			t.Logf("first error=%v, persisted=%+v, requests=%v, downloads=%d", firstErr, first, requests, downloader.calls)
			t.Logf("restart error=%v, persisted=%+v", restartErr, restarted)
			want := savedState{slot: `{"video": "-9_43_fixture_key"}`, status: domain.StatusPending, ids: "[]"}
			if tc.confirmed {
				want = savedState{slot: `"` + attachment + `"`, attachment: attachment, status: domain.StatusCompleted, ids: "[420]"}
				wantCalls := []string{"/method/video.save", "/video-upload", "/method/video.get", "/method/wall.createComment", "/method/wall.getComment"}
				if firstErr != nil || restartErr != nil || first != want || restarted != want || downloader.calls != 1 ||
					!slices.Equal(requests, wantCalls) {
					t.Fatal("подтверждённое видео должно завершить перенос через точное нативное вложение")
				}
			} else if !errors.Is(firstErr, repository.ErrVKUploadPending) || !errors.Is(restartErr, repository.ErrVKUploadPending) ||
				first != want || restarted != want || downloader.calls != 1 ||
				!slices.Equal(requests, []string{"/method/video.save", "/video-upload"}) {
				t.Fatal("нужно сохранить ID до передачи и оставить загрузку неподтверждённой без повтора и публикации")
			}
		})
	}
}

func TestPostVideoUploadReservationOnIsolatedPostgres(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reply     map[string]any
		confirmed bool
	}{
		{name: "empty_json", reply: map[string]any{}},
		{name: "confirmed_by_size", reply: map[string]any{"response": map[string]int{"size": 3}}, confirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			payload := uploadVideoFixture(t)
			openDB := openIsolatedAuditDB(t)
			db := openDB()
			if err := repository.RunMigrations(db); err != nil {
				t.Fatal(err)
			}
			const reservation = "-9_43_fixture_key"
			post := &domain.Post{TelegramChannelID: 8, TelegramMessageID: 40, VKGroupID: 9, MediaCount: 1,
				CreatedAt: time.Unix(1, 0), Status: domain.StatusPending}
			media := &domain.Media{TelegramFileID: "fixture", TelegramMessageID: 40,
				TelegramFileType: domain.MediaTypeVideo, Status: domain.StatusPending}
			if err := repository.NewPostRepository(db).CreateWithMedia(ctx, post, []*domain.Media{media}); err != nil {
				t.Fatal(err)
			}
			type savedState struct {
				reservation string
				id          string
				status      string
				pending     bool
			}
			readState := func(ctx context.Context, db *sql.DB) (savedState, error) {
				var s savedState
				err := db.QueryRowContext(ctx, `
					SELECT vk_video_reservation, COALESCE(vk_attachment_id, ''), status, vk_upload_pending
					FROM media WHERE post_id = $1`, post.ID).
					Scan(&s.reservation, &s.id, &s.status, &s.pending)
				return s, err
			}
			var mu sync.Mutex
			var calls []string
			log := &audioUploadLog{}
			uploadDB := db
			client := newPublicationHTTPClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls = append(calls, r.URL.Path)
				mu.Unlock()
				switch r.URL.Path {
				case "/method/video.save":
					publicationJSON(t, w, map[string]any{"response": map[string]any{
						"upload_url": "https://api.vk.com/video-upload", "owner_id": -9, "video_id": 43, "access_key": "fixture_key",
					}})
				case "/video-upload":
					s, err := readState(r.Context(), uploadDB)
					if err != nil || s != (savedState{reservation: reservation, status: domain.StatusPending, pending: true}) {
						t.Errorf("до multipart не сохранена отдельная незавершённая квитанция: %+v, %v", s, err)
					}
					publicationJSON(t, w, tc.reply)
				case "/method/video.get":
					if r.FormValue("videos") != reservation {
						t.Error("проверен другой объект вместо сохранённого видео")
					}
					publicationJSON(t, w, map[string]any{"response": map[string]any{
						"items": []map[string]any{{"owner_id": -9, "id": 43, "player": "https://vk.example/player"}},
					}})
				default:
					t.Errorf("неожиданный запрос %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}, log)
			downloads := 0
			downloader := &MockTGClient{DownloadMediaFunc: func(context.Context, int64, int, int, int64) (*telegram.DownloadedFile, error) {
				downloads++
				return &telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: "fixture.mp4", Data: payload}, nil
			}}
			service := &MigrationService{tgClient: downloader, mediaRepo: repository.NewMediaRepository(db),
				cfg: &config.Config{RetryMaxAttempts: 3}, log: log, vkClient: client}

			first, _, firstErr := service.processMedia(ctx, post)
			state, dbErr := readState(ctx, db)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openDB()
			service = &MigrationService{tgClient: downloader, mediaRepo: repository.NewMediaRepository(db),
				cfg: &config.Config{RetryMaxAttempts: 3}, log: log,
				vkClient: vk.NewClient(vk.StaticToken("fixture-token"), ratelimiter.New(100), log)}
			resumed, _, resumeErr := service.processMedia(ctx, post)

			mu.Lock()
			requests := slices.Clone(calls)
			mu.Unlock()
			wantRequests := []string{"/method/video.save", "/video-upload"}
			if tc.confirmed {
				wantRequests = append(wantRequests, "/method/video.get")
			}
			if dbErr != nil || downloads != 1 || !slices.Equal(requests, wantRequests) {
				t.Fatalf("чтение БД: %v, скачивания: %d, запросы: %v", dbErr, downloads, requests)
			}
			if tc.confirmed {
				want := []string{"video" + reservation}
				if firstErr != nil || resumeErr != nil || !slices.Equal(first, want) || !slices.Equal(resumed, want) ||
					state != (savedState{id: reservation, status: domain.StatusCompleted}) {
					t.Fatalf("подтверждённое видео не переиспользовано: %+v, %v, %v, %v, %v", state, first, resumed, firstErr, resumeErr)
				}
			} else if !errors.Is(firstErr, repository.ErrVKUploadPending) || !errors.Is(resumeErr, repository.ErrVKUploadPending) ||
				len(first) != 0 || len(resumed) != 0 ||
				state != (savedState{reservation: reservation, status: domain.StatusPending, pending: true}) {
				t.Fatalf("видео без квитанции вышло из неопределённого состояния: %+v, %v, %v, %v, %v", state, first, resumed, firstErr, resumeErr)
			}
		})
	}
}
