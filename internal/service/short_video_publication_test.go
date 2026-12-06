package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestPublishProcessingShortVideo(t *testing.T) {
	for _, tc := range []struct {
		name, video, outcome string
	}{
		{"принят VK", `{"owner_id":-9,"id":43,"processing":1,"type":"short_video"}`, "accepted"},
		{"явный отказ и повтор после отсрочки", `{"owner_id":-9,"id":43,"processing":1,"type":"short_video"}`, "rejected"},
		{"неопределённый ответ", `{"owner_id":-9,"id":43,"processing":1,"type":"short_video"}`, "unknown"},
		{"чужое вложение и перезапуск", `{"owner_id":-9,"id":43,"processing":1,"type":"short_video"}`, "mismatch"},
		{"видео отсутствует", "", "waiting"},
		{"VK вернул чужой клип", `{"owner_id":-10,"id":43,"processing":1,"type":"short_video"}`, "waiting"},
		{"клип исчез после первого чтения", `{"owner_id":-9,"id":43,"processing":1,"type":"short_video"}`, "stale"},
		{"обычное видео обрабатывается", `{"owner_id":-9,"id":43,"processing":1,"type":"video"}`, "waiting"},
		{"неизвестное состояние клипа", `{"owner_id":-9,"id":43,"processing":2,"type":"short_video"}`, "waiting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const attachment = "video-9_43_fixture_key"
				const postID = 42
				const vkID = 420
				row := &domain.Comment{ID: 1, TelegramMessageID: 38, TelegramMediaThreadID: 40, VKAttachment: attachment, Status: domain.StatusPending}
				post := &domain.Post{ID: 14, VKGroupID: 9, VKPostID: postID}
				repo := publicationRepo(t, []*domain.Comment{row})
				repo.MarkFailedFunc = func(_ context.Context, id int64, _ string, after *time.Time) error {
					if id != row.ID || after == nil || !after.After(time.Now()) {
						t.Fatalf("ожидалась отсрочка повтора для %d, получено %d, %v", row.ID, id, after)
					}
					row.Status, row.RetryAfter = domain.StatusFailed, after
					return nil
				}
				var firstCheck time.Time
				var checks, creates, reads int
				var guid string
				outcome := tc.outcome
				original := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = original })
				http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/method/video.get":
						checks++
						if firstCheck.IsZero() {
							firstCheck = time.Now()
						}
						if r.FormValue("videos") != strings.TrimPrefix(attachment, "video") {
							t.Fatal("проверено другое вложение")
						}
						video := tc.video
						if outcome == "stale" && checks > 1 {
							video = ""
						}
						publicationJSON(t, w, json.RawMessage(`{"response":{"items":[`+video+`]}}`))
					case "/method/wall.createComment":
						creates++
						if !row.VKPublicationPending || time.Since(firstCheck) < 90*time.Second ||
							r.FormValue("attachments") != attachment || r.FormValue("post_id") != "42" {
							t.Fatal("публикация без ожидания, резервации или сохранённого вложения")
						}
						if got := r.FormValue("guid"); got == "" || guid != "" && got != guid {
							t.Fatal("отсутствует или изменился GUID")
						} else {
							guid = got
						}
						switch outcome {
						case "rejected":
							publicationJSON(t, w, map[string]any{"error": map[string]any{"error_code": api.ErrTooMany}})
						case "unknown":
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write([]byte("{"))
						default:
							publicationJSON(t, w, map[string]any{"response": map[string]int{"comment_id": vkID}})
						}
					case "/method/wall.getComment":
						reads++
						if row.Status == domain.StatusCompleted || row.VKPublicationPending ||
							!slices.Equal(row.VKCommentIDs, []int64{vkID}) || r.FormValue("comment_id") != "420" {
							t.Fatal("проверка началась без сохранённого ID или после завершения")
						}
						visible := attachment
						if outcome == "mismatch" {
							visible = "video-9_44"
						}
						publicationJSON(t, w, map[string]any{"response": map[string]any{"items": []map[string]any{{
							"id": vkID, "post_id": postID, "attachments": publicationAttachments(t, visible),
						}}}})
					default:
						t.Fatalf("неожиданный вызов VK %s", r.URL.Path)
					}
				})
				run := func() error {
					log := nopLogger{}
					svc := &MigrationService{commentRepo: repo, cfg: &config.Config{}, log: log,
						vkClient: vk.NewClient(vk.StaticToken("fixture"), ratelimiter.New(100), log)}
					return svc.migrateComments(t.Context(), post, postID, true, false)
				}

				err := run()

				switch outcome {
				case "waiting", "stale":
					if !errors.Is(err, vk.ErrCommentVideosProcessing) || creates != 0 || reads != 0 || row.VKPublicationPending || row.Status == domain.StatusCompleted {
						t.Fatalf("ожидание: ошибка %v, публикации %d, чтения %d, запись %+v", err, creates, reads, row)
					}
				case "accepted":
					if err != nil || creates != 1 || reads != 1 || row.Status != domain.StatusCompleted {
						t.Fatalf("публикация: ошибка %v, публикации %d, чтения %d, запись %+v", err, creates, reads, row)
					}
				case "rejected":
					if !errors.Is(err, api.ErrTooMany) || creates != 1 || row.VKPublicationPending || row.RetryAfter == nil {
						t.Fatalf("отказ: ошибка %v, публикации %d, запись %+v", err, creates, row)
					}
					if err := run(); err == nil || creates != 1 {
						t.Fatalf("публикация повторилась до срока: %v, вызовов %d", err, creates)
					}
					time.Sleep(time.Until(*row.RetryAfter))
					firstCheck, outcome = time.Time{}, "accepted"
					err = run()
					if err != nil || creates != 2 || row.Status != domain.StatusCompleted {
						t.Fatalf("отложенный повтор: ошибка %v, публикации %d, запись %+v", err, creates, row)
					}
				case "unknown":
					if err == nil || creates != 1 || !row.VKPublicationPending || len(row.VKCommentIDs) != 0 {
						t.Fatalf("неизвестный исход: ошибка %v, публикации %d, запись %+v", err, creates, row)
					}
					if err := run(); err == nil || creates != 1 || reads != 0 || !row.VKPublicationPending {
						t.Fatalf("перезапуск после неизвестного исхода: ошибка %v, публикации %d, чтения %d", err, creates, reads)
					}
				case "mismatch":
					if !errors.Is(err, vk.ErrCommentAttachmentsMissing) || creates != 1 || !slices.Equal(row.VKCommentIDs, []int64{vkID}) || row.Status == domain.StatusCompleted {
						t.Fatalf("несовпадение: ошибка %v, публикации %d, запись %+v", err, creates, row)
					}
					outcome = "accepted"
					err = run()
					if err != nil || creates != 1 || reads != 2 || row.Status != domain.StatusCompleted {
						t.Fatalf("перезапуск с сохранённым ID: ошибка %v, публикации %d, чтения %d, запись %+v", err, creates, reads, row)
					}
				}
			})
		})
	}
}
