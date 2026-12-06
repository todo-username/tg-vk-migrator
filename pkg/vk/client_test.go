package vk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

type fakeTokens struct {
	current   string
	refreshes int
}

func (f *fakeTokens) AccessToken(context.Context) (string, error) { return f.current, nil }

func (f *fakeTokens) ForceRefresh(_ context.Context, failed string) (string, error) {
	if failed == f.current {
		f.refreshes++
		f.current = fmt.Sprintf("token-%d", f.refreshes+1)
	}
	return f.current, nil
}

func newTestClient(t *testing.T, tokens TokenProvider, handler http.HandlerFunc) *Client {
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := NewClient(tokens, ratelimiter.New(100), logger.NewLogger())
	c.api.MethodURL = srv.URL + "/method/"
	return c
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, body)
}

func TestHandlerRefreshesTokenOnAuthError(t *testing.T) {
	tokens := &fakeTokens{current: "token-1"}
	var seen []string
	c := newTestClient(t, tokens, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		seen = append(seen, auth)
		if auth != "Bearer token-2" {
			writeJSON(w, `{"error":{"error_code":5,"error_msg":"User authorization failed"}}`)
			return
		}
		writeJSON(w, `{"response":{"upload_url":"https://upload.example","album_id":1,"user_id":1}}`)
	})

	if err := c.CheckWallUpload(context.Background(), 1); err != nil {
		t.Fatalf("CheckWallUpload: %v", err)
	}
	if tokens.refreshes != 1 || len(seen) != 2 || seen[0] != "Bearer token-1" {
		t.Fatalf("refreshes=%d, requests=%v", tokens.refreshes, seen)
	}
}

func TestCheckWallUploadGroupToken(t *testing.T) {
	c := newTestClient(t, StaticToken("group-token"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"error":{"error_code":27,"error_msg":"Group authorization failed: method is unavailable with group auth."}}`)
	})

	err := c.CheckWallUpload(context.Background(), 1)
	if err == nil || !strings.Contains(err.Error(), "community token") {
		t.Fatalf("ожидалась понятная ошибка о токене сообщества, получено: %v", err)
	}
}

func TestCreateCommentWithPhotoAndNoText(t *testing.T) {
	c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.createComment" || r.FormValue("owner_id") != "-10" ||
			r.FormValue("post_id") != "67" || r.FormValue("message") != "" ||
			r.FormValue("attachments") != "photo20_30" || r.FormValue("guid") != "comment-7" {
			t.Errorf("неожиданный запрос создания комментария: %s %v", r.URL.Path, r.Form)
		}
		writeJSON(w, `{"response":{"comment_id":42}}`)
	})

	if id, err := c.CreateComment(context.Background(), 10, 67, 0, "", "comment-7", "photo20_30"); err != nil || id != 42 {
		t.Fatalf("ID комментария = %d, ошибка = %v", id, err)
	}
}

func TestCreateCommentReplyWaitsForVideoPlayer(t *testing.T) {
	var checks atomic.Int32
	c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/video.get":
			if r.FormValue("videos") != "20_30" {
				t.Errorf("unexpected videos: %s", r.FormValue("videos"))
			}
			if checks.Add(1) == 1 {
				writeJSON(w, `{"response":{"items":[{"owner_id":20,"id":30,"processing":1,"player":"https://example.com/player"}]}}`)
				return
			}
			writeJSON(w, `{"response":{"items":[{"owner_id":20,"id":30,"player":"https://example.com/player"}]}}`)
		case "/method/wall.createComment":
			if checks.Load() != 2 || r.FormValue("post_id") != "67" ||
				r.FormValue("reply_to_comment") != "42" || r.FormValue("attachments") != "video20_30" {
				t.Errorf("unexpected reply request after %d checks: %v", checks.Load(), r.Form)
			}
			writeJSON(w, `{"response":{"comment_id":43}}`)
		default:
			t.Errorf("unexpected API method: %s", r.URL.Path)
		}
	})
	attachments, err := c.PrepareCommentVideos(t.Context(), []string{"video20_30"})
	if err != nil {
		t.Fatalf("prepare videos = %v, %v", attachments, err)
	}
	if id, err := c.CreateComment(t.Context(), 10, 67, 42, "", "nested-8", attachments...); err != nil || id != 43 {
		t.Fatalf("reply ID = %d, error = %v", id, err)
	}
}

func TestPrepareCommentVideosKeepsNativeClipWithoutPlayer(t *testing.T) {
	var checks atomic.Int32
	c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/video.get" {
			t.Errorf("unexpected API method: %s", r.URL.Path)
		}
		checks.Add(1)
		writeJSON(w, `{"response":{"items":[
			{"owner_id":-20,"id":30,"duration":0,"type":"short_video"},
			{"owner_id":-20,"id":31,"processing":1},
			{"owner_id":-20,"id":32,"player":"https://example.com/player"}
		]}}`)
	})
	attachments, err := c.prepareCommentVideos(t.Context(), []string{
		"photo20_1", "video-20_30", "video-20_31", "video-20_32",
	}, 200*time.Millisecond)
	if !errors.Is(err, ErrCommentVideosProcessing) || strings.Join(attachments, ",") != "photo20_1,video-20_30,video-20_31,video-20_32" {
		t.Fatalf("prepare videos = %v, %v", attachments, err)
	}
	if checks.Load() != 1 {
		t.Fatalf("video.get calls = %d", checks.Load())
	}
}

func TestUploadDocumentReportsUploadServerAccessDenied(t *testing.T) {
	c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/docs.getWallUploadServer" {
			t.Errorf("неожиданный метод: %s", r.URL.Path)
		}
		writeJSON(w, `{"error":{"error_code":15,"error_msg":"Access denied: User can't upload docs to this group"}}`)
	})
	if _, _, err := c.UploadDocument(context.Background(), 10, []byte("audio"), "voice.ogg"); !errors.Is(err, ErrDocumentUploadDenied) {
		t.Fatalf("ожидался отказ в доступе к серверу загрузки, получено %v", err)
	}
}

func TestUploadMP3SetsContentTypeAndTitle(t *testing.T) {
	const fileName = "голос.mp3"
	c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/docs.getWallUploadServer":
			writeJSON(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload"}}`, r.Host))
		case "/upload":
			f, header, err := r.FormFile("file")
			if err != nil {
				t.Errorf("не удалось прочитать файл: %v", err)
				return
			}
			f.Close()
			if header.Filename != fileName || header.Header.Get("Content-Type") != "audio/mpeg" {
				t.Errorf("неожиданные заголовки: %v", header.Header)
			}
			writeJSON(w, `{"file":"uploaded-file"}`)
		case "/method/docs.save":
			if got := r.FormValue("title"); got != fileName {
				t.Errorf("имя сохранённого документа = %q, ожидалось %q", got, fileName)
			}
			writeJSON(w, `{"response":{"type":"doc","doc":{"owner_id":-10,"id":42}}}`)
		default:
			t.Errorf("неожиданный запрос %s", r.URL.Path)
		}
	})
	if kind, id, err := c.UploadDocument(context.Background(), 10, []byte("ID3"), fileName); err != nil || kind != "doc" || id != "-10_42" {
		t.Fatalf("вложение = %s%s, ошибка = %v", kind, id, err)
	}
}

func TestUploadDocumentDistinguishesMP3Rejection(t *testing.T) {
	c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/method/docs.getWallUploadServer" {
			writeJSON(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload"}}`, r.Host))
			return
		}
		writeJSON(w, `{"error":"wrong_mp3_file"}`)
	})
	_, _, err := c.UploadDocument(context.Background(), 10, []byte("ID3"), "voice.mp3")
	if !IsDocumentFormatRejected(err) {
		t.Fatalf("отказ MP3 должен переключать формат, получено %v", err)
	}
}

func TestEditCommentReplacesAttachment(t *testing.T) {
	c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.editComment" || r.FormValue("owner_id") != "-10" ||
			r.FormValue("comment_id") != "104" || r.FormValue("attachments") != "doc-10_42" {
			t.Errorf("неожиданный запрос редактирования: %s %v", r.URL.Path, r.Form)
		}
		writeJSON(w, `{"response":1}`)
	})
	if err := c.EditComment(context.Background(), 10, 104, "", "doc-10_42"); err != nil {
		t.Fatal(err)
	}
}

func TestCommentWithOnlyVideoLink(t *testing.T) {
	c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.getComment" || r.FormValue("owner_id") != "-10" {
			t.Errorf("unexpected request: %s %v", r.URL.Path, r.Form)
		}
		writeJSON(w, `{"response":{"items":[
			{"id":201,"text":"Автор\nhttps://vk.ru/clip-10_20","attachments":[]},
			{"id":202,"text":"https://vk.ru/clip-10_20","attachments":[{"type":"video"}]}
		]}}`)
	})
	text, link, err := c.CommentWithOnlyVideoLink(t.Context(), 10, 201, "-10_20")
	if err != nil || text != "Автор" || link != "https://vk.ru/clip-10_20" {
		t.Fatalf("text = %q, link = %q, error = %v", text, link, err)
	}
	_, link, err = c.CommentWithOnlyVideoLink(t.Context(), 10, 202, "-10_20")
	if err != nil || link != "" {
		t.Fatalf("comment with an attachment must be left alone: link = %q, error = %v", link, err)
	}
}

func TestCreateCommentCancellationBeforeRateLimitDoesNotReachVK(t *testing.T) {
	client := newTestClient(t, StaticToken("token"), func(http.ResponseWriter, *http.Request) {
		t.Error("canceled comment reached VK")
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := client.CreateComment(ctx, 9, 42, 0, "caption", "guid")

	if !errors.Is(err, context.Canceled) || !PublicationRejected(err) {
		t.Fatalf("preflight cancellation = %v", err)
	}
}

func TestUploadDocumentUnknownErrorIsNotAFormatRejection(t *testing.T) {
	client := newTestClient(t, StaticToken("token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/method/docs.getWallUploadServer" {
			writeJSON(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload"}}`, r.Host))
			return
		}
		writeJSON(w, `{"error":"internal_error"}`)
	})

	_, _, err := client.UploadDocument(t.Context(), 9, []byte("ID3"), "audio.mp3")

	if err == nil || IsDocumentFormatRejected(err) {
		t.Fatalf("unknown result classified as a format rejection: %v", err)
	}
}

func TestDocumentSaveErrorDoesNotExposeUploadCredentials(t *testing.T) {
	const secret = "signed-upload-secret"
	client := newTestClient(t, StaticToken("fixture-token"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/docs.getWallUploadServer":
			writeJSON(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload?signature=%s"}}`, r.Host, secret))
		case "/upload":
			writeJSON(w, `{"file":"fixture-receipt"}`)
		case "/method/docs.save":
			writeJSON(w, fmt.Sprintf(`{"error":{"error_code":10,"error_msg":"internal failure with signature=%s","request_params":[{"key":"access_token","value":"fixture-token"}]}}`, secret))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	_, _, err := client.UploadDocument(t.Context(), 9, []byte("ID3"), "voice.mp3")

	if err == nil || !strings.Contains(err.Error(), "10") || strings.Contains(err.Error(), secret) ||
		strings.Contains(err.Error(), "fixture-token") || errors.Is(err, ErrUploadBeforeSave) {
		t.Fatalf("unsafe or incorrectly classified error: %v", err)
	}
}

func TestMediaTransferFailureRespectsSaveBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		beforeSave   bool
	}{
		{"photo", "/method/photos.getWallUploadServer", true},
		{"story", "/method/stories.getPhotoUploadServer", true},
		{"video", "/method/video.save", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, StaticToken("fixture-token"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case tc.method:
					if tc.name == "video" && r.FormValue("wallpost") != "0" {
						t.Error("video.save must explicitly disable wall publication")
					}
					writeJSON(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload?signature=secret","owner_id":-9,"video_id":42}}`, r.Host))
				case "/upload":
					w.WriteHeader(http.StatusBadGateway)
				default:
					t.Errorf("unexpected method %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			var err error

			switch tc.name {
			case "photo":
				_, _, err = client.UploadPhoto(t.Context(), 9, []byte("fixture"), "photo.jpg")
			case "story":
				_, err = client.UploadStoryMedia(t.Context(), 9, []byte("fixture"), false)
			case "video":
				_, _, err = client.UploadVideo(t.Context(), 9, []byte("fixture"), "video.mp4")
			}

			if err == nil || errors.Is(err, ErrUploadBeforeSave) != tc.beforeSave ||
				errors.Is(err, ErrDocumentTransferTimeout) || strings.Contains(err.Error(), "signature") {
				t.Fatalf("transfer failure classification: %v", err)
			}
		})
	}
}

func TestDocumentTransferSeparatesHTTP413FromTemporaryFailures(t *testing.T) {
	for _, tt := range []struct {
		status   int
		tooLarge bool
	}{
		{http.StatusRequestEntityTooLarge, true}, {http.StatusGatewayTimeout, false},
	} {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			// Arrange
			c := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/method/docs.getWallUploadServer":
					writeJSON(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload"}}`, r.Host))
				case "/upload":
					w.WriteHeader(tt.status)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			})

			// Act
			_, _, err := c.UploadDocument(t.Context(), 9, []byte("data"), "file.pdf")

			// Assert
			if !errors.Is(err, ErrUploadBeforeSave) || !errors.Is(err, ErrDocumentTransfer) ||
				errors.Is(err, ErrDocumentTooLarge) != tt.tooLarge {
				t.Fatalf("HTTP %d classification: %v", tt.status, err)
			}
		})
	}
}
