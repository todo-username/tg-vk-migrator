package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

// Синхронный транспорт позволяет synctest управлять реальным таймером ожидания готовности.
type commentVKTransport http.HandlerFunc

func (transport commentVKTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	transport(recorder, req)
	return recorder.Result(), nil
}

type videoCommentDownload struct {
	TelegramDownloader
	file  telegram.DownloadedFile
	calls int
}

func (d *videoCommentDownload) VisitCommentAttachments(_ context.Context, _ int64, _, _, _ int, _ int64, visit func(func() (*telegram.DownloadedFile, error)) error) error {
	return visit(func() (*telegram.DownloadedFile, error) {
		d.calls++
		return &d.file, nil
	})
}

func TestMigrateCommentVideosWaitsAndResumesWithoutUploadingAgain(t *testing.T) {
	voice := audioFixture(t, "-c:a", "libopus", "-f", "ogg", "pipe:1")
	music := audioFixture(t, "-c:a", "aac", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", "pipe:1")
	video := runAudioTool(t, nil, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=s=64x64:d=0.4",
		"-c:v", "libx264", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", "pipe:1")
	for _, tc := range []struct {
		name      string
		file      telegram.DownloadedFile
		dropFirst bool
	}{
		{"ordinary", telegram.DownloadedFile{Type: domain.MediaTypeVideo, FileName: "v.mp4", Data: video}, true},
		{"voice", telegram.DownloadedFile{Type: domain.MediaTypeAudio, FileName: "v.ogg", Data: voice,
			Audio: telegram.AudioMetadata{Voice: true}}, false},
		{"music", telegram.DownloadedFile{Type: domain.MediaTypeAudio, FileName: "v.m4a", Data: music,
			Audio: telegram.AudioMetadata{Title: "Track", Performer: "Artist"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const expected = "video-9_43_fixture_key"
				const caption = "Author\nOriginal link https://vk.ru/video-9_43_fixture_key"
				const postID = 469
				var firstCheck time.Time
				var saves, uploads, creates, edits int
				var storedMedia string
				original := http.DefaultTransport
				defer func() { http.DefaultTransport = original }()
				http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/method/video.save":
						saves++
						publicationJSON(t, w, map[string]any{"response": map[string]any{
							"upload_url": "https://api.vk.com/video-upload", "owner_id": -9, "video_id": 43, "access_key": "fixture_key",
						}})
					case "/video-upload":
						uploads++
						publicationJSON(t, w, map[string]int{"video_id": 43})
					case "/method/video.get":
						if r.FormValue("videos") != strings.TrimPrefix(expected, "video") {
							t.Errorf("wrong video.get identity: %q", r.FormValue("videos"))
						}
						if firstCheck.IsZero() {
							firstCheck = time.Now()
						}
						processing := 0
						if time.Since(firstCheck) < 95*time.Second {
							processing = 1
						}
						publicationJSON(t, w, map[string]any{"response": map[string]any{"items": []map[string]int{
							{"owner_id": -9, "id": 43, "processing": processing},
						}}})
					case "/method/wall.createComment", "/method/wall.editComment":
						if time.Since(firstCheck) < 95*time.Second || r.FormValue("attachments") != expected || r.FormValue("message") != caption {
							t.Errorf("unexpected publication parameters: time=%v message=%q attachments=%q", time.Since(firstCheck), r.FormValue("message"), r.FormValue("attachments"))
						}
						storedMedia = expected
						if r.URL.Path == "/method/wall.createComment" {
							creates++
							if tc.dropFirst {
								storedMedia = ""
							}
							publicationJSON(t, w, map[string]any{"response": map[string]int{"comment_id": 420}})
						} else {
							edits++
							if r.FormValue("comment_id") != "420" {
								t.Errorf("repair targeted comment %s", r.FormValue("comment_id"))
							}
							publicationJSON(t, w, map[string]int{"response": 1})
						}
					case "/method/wall.getComment":
						publicationJSON(t, w, map[string]any{"response": map[string]any{"items": []map[string]any{{
							"id": 420, "post_id": postID, "text": caption, "attachments": publicationAttachments(t, storedMedia),
						}}}})
					default:
						t.Errorf("unexpected VK request %s", r.URL)
						w.WriteHeader(http.StatusBadRequest)
					}
				})
				row := &domain.Comment{ID: 1, TelegramMessageID: 38, TelegramMediaThreadID: 40,
					Text: "Original link https://vk.ru/video-9_43_fixture_key", TelegramHeader: "Author"}
				repo := publicationRepo(t, []*domain.Comment{row})
				repo.SaveAttachmentFunc = func(_ context.Context, _ int64, id string) error {
					row.VKAttachment = id
					return nil
				}
				downloader := &videoCommentDownload{file: tc.file}
				post := &domain.Post{ID: 14, VKGroupID: 9, VKPostID: postID}
				log := &audioUploadLog{}
				run := func() error {
					service := &MigrationService{tgClient: downloader, commentRepo: repo, cfg: &config.Config{}, log: log,
						vkClient: vk.NewClient(vk.StaticToken("fixture"), ratelimiter.New(100), log)}
					return service.migrateComments(t.Context(), post, postID, false, false)
				}

				if err := run(); !errors.Is(err, vk.ErrCommentVideosProcessing) || time.Since(firstCheck) < 90*time.Second ||
					creates != 0 || row.Status == domain.StatusCompleted || row.VKAttachment != expected || row.VKPublicationPending {
					t.Fatalf("first cycle = %v, elapsed=%v, creates=%d, row=%+v", err, time.Since(firstCheck), creates, row)
				}
				if err := run(); !errors.Is(err, vk.ErrCommentVideosProcessing) || time.Since(firstCheck) >= 95*time.Second ||
					creates != 0 || saves != 1 || uploads != 1 || downloader.calls != 1 {
					t.Fatalf("restart while processing: err=%v elapsed=%v creates=%d saves=%d uploads=%d downloads=%d",
						err, time.Since(firstCheck), creates, saves, uploads, downloader.calls)
				}
				time.Sleep(6 * time.Second)
				err := run()
				if tc.dropFirst {
					if !errors.Is(err, vk.ErrCommentAttachmentsMissing) || row.Status == domain.StatusCompleted ||
						row.VKPublicationPending || !slices.Equal(row.VKCommentIDs, []int64{420}) {
						t.Fatalf("VK omitted media: err=%v row=%+v", err, row)
					}
					err = run()
				}
				if err != nil || row.Status != domain.StatusCompleted || creates != 1 || saves != 1 || uploads != 1 ||
					downloader.calls != 1 || storedMedia != expected || (edits == 1) != tc.dropFirst {
					t.Fatalf("final state: err=%v row=%+v downloads=%d saves=%d uploads=%d creates=%d edits=%d media=%q",
						err, row, downloader.calls, saves, uploads, creates, edits, storedMedia)
				}
			})
		})
	}
}

func TestSyncLinkEditRestoresHistoricalVideoInPlace(t *testing.T) {
	const videoID = "video-9_43_fixture_key"
	const originalText = "Author (@author)\nOriginal link https://vk.ru/" + videoID
	const sentText = originalText + "\nhttps://vk.ru/" + videoID
	const commentID = 40
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()

	locked := false
	writes, edits := 0, 0
	var deleted bool
	visibleText, visibleMedia := sentText, "photo-9_11"
	processing := 1
	http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/video.get":
			publicationJSON(t, w, map[string]any{"response": map[string]any{"items": []map[string]int{
				{"owner_id": -9, "id": 43, "processing": processing},
			}}})
		case "/method/wall.getComment":
			attachments := publicationAttachments(t, visibleMedia)
			attachments = append(attachments, map[string]any{"type": "link", "link": map[string]string{"url": "https://vk.ru/" + videoID}})
			publicationJSON(t, w, map[string]any{"response": map[string]any{"items": []map[string]any{{
				"id": commentID, "post_id": 553, "reply_to_comment": 22, "text": visibleText,
				"attachments": attachments,
			}}}})
		case "/method/wall.editComment":
			edits++
			if !locked || r.FormValue("comment_id") != strconv.Itoa(commentID) ||
				r.FormValue("message") != originalText || r.FormValue("attachments") != "photo-9_11,"+videoID ||
				r.FormValue("reply_to_comment") != "" {
				t.Errorf("wrong repair request: %v", r.Form)
			}
			visibleText, visibleMedia = originalText, "photo-9_11,"+videoID
			if edits == 1 {
				// Имитируем потерю ответа после того, как VK применил правку.
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			publicationJSON(t, w, map[string]int{"response": 1})
		default:
			t.Errorf("unexpected VK request %s", r.URL)
		}
	})
	payload, err := json.Marshal(domain.PostLinkEdit{
		OriginalText: originalText, SentText: sentText, Attachments: []string{"photo-9_11"},
		VideoAttachments: []string{"photo-9_11", videoID},
	})
	if err != nil {
		t.Fatal(err)
	}
	conn := &linkEditSQLConn{t: t, locked: &locked, payload: payload}
	conn.writes = func(query string, args []driver.NamedValue) {
		writes++
		if strings.Contains(query, "DELETE FROM post_link_edits") {
			deleted = true
			return
		}
		var plan domain.PostLinkEdit
		if err := json.Unmarshal(args[2].Value.([]byte), &plan); err != nil {
			t.Fatal(err)
		}
		if plan.SentText != sentText || !slices.Equal(plan.VideoAttachments, []string{"photo-9_11", videoID}) {
			t.Fatalf("pending recovery was discarded or changed: %+v", plan)
		}
		conn.payload = args[2].Value.([]byte)
	}
	db := sql.OpenDB(linkEditConnector{conn: conn})
	defer db.Close()
	repo := &MockCommentRepository{}
	repo.LockPostFunc = func(_ context.Context, id int64) (repository.CommentRepositoryInterface, func(), error) {
		if id != 2 {
			t.Fatalf("wrong post lock: %d", id)
		}
		locked = true
		return repo, func() { locked = false }, nil
	}
	svc := &MigrationService{commentRepo: repo, postRepo: repository.NewPostRepository(db),
		vkClient: vk.NewClient(vk.StaticToken("fixture"), ratelimiter.New(100), nopLogger{})}
	mapping := domain.ChannelMapping{VKGroupID: 9, TelegramChannelID: 10}
	edit := repository.PendingPostLinkEdit{ChannelMapping: mapping, PostID: 2, VKPostID: 553, VKCommentID: commentID}
	if err := svc.syncLinkEdit(t.Context(), mapping, edit); err != nil || edits != 0 || writes != 1 || deleted {
		t.Fatalf("processing: error=%v edits=%d writes=%d deleted=%t", err, edits, writes, deleted)
	}

	processing = 0
	if err := svc.syncLinkEdit(t.Context(), mapping, edit); err == nil || edits != 1 || writes != 2 || deleted {
		t.Fatalf("lost response: error=%v edits=%d writes=%d deleted=%t", err, edits, writes, deleted)
	}

	if err := svc.syncLinkEdit(t.Context(), mapping, edit); err != nil || edits != 1 || writes != 3 || !deleted ||
		visibleText != originalText || visibleMedia != "photo-9_11,"+videoID {
		t.Fatalf("recovered: error=%v edits=%d writes=%d deleted=%t text=%q media=%q",
			err, edits, writes, deleted, visibleText, visibleMedia)
	}
}
