package vk

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/telegram-vk-migrator/pkg/logger"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
)

func TestCheckCommentVideosPreservesKeyAndMatchesReturnedID(t *testing.T) {
	client := newTestClient(t, StaticToken("token"), func(w http.ResponseWriter, r *http.Request) {
		if got := r.FormValue("videos"); got != "-20_30_key,21_31" {
			t.Errorf("videos = %q", got)
		}
		writeJSON(w, `{"response":{"items":[{"owner_id":-20,"id":30,"type":"short_video"},{"owner_id":21,"id":31,"player":"https://example.test/player"}]}}`)
	})
	attachments := []string{"photo-20_7", "video-20_30_key", "video21_31"}

	got, err := client.CheckCommentVideos(t.Context(), attachments, nil)

	if err != nil || !slices.Equal(got, attachments) {
		t.Fatalf("attachments = %v, err = %v", got, err)
	}
}

func TestCheckCommentVideosRejectsMalformedIDBeforeCallingVK(t *testing.T) {
	client := newTestClient(t, StaticToken("token"), func(w http.ResponseWriter, r *http.Request) {
		t.Error("malformed attachment reached VK")
		writeJSON(w, `{"response":{"items":[]}}`)
	})

	_, err := client.CheckCommentVideos(t.Context(), []string{"video--20_30"}, nil)

	if err == nil {
		t.Fatal("expected invalid attachment error")
	}
}

type videoReadinessLog struct {
	logger.Logger
	warnings []string
}

func (l *videoReadinessLog) Warn(msg string, fields ...any) {
	l.warnings = append(l.warnings, fmt.Sprintln(fields...))
}

func TestCheckCommentVideosHandlesIncompleteResponseAndProcessing(t *testing.T) {
	calls := 0
	client := newTestClient(t, StaticToken("token"), func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			if got := r.FormValue("videos"); got != "-20_30,-20_31_key,-20_32" {
				t.Errorf("unexpected first video.get query: %q", got)
			}
			writeJSON(w, `{"response":{"count":3,"items":[
				{"owner_id":-20,"id":31,"processing":1,"type":"video","player":"https://example.test/signed","access_key":"private-fixture-key"},
				{"owner_id":-20,"id":30,"type":"video","access_key":"recovered"},
				{"owner_id":-21,"id":32,"player":"https://example.test/other-owner"}
			]}}`)
		case 2:
			if got := r.FormValue("videos"); got != "-20_31_key,-20_32" {
				t.Errorf("unexpected second video.get query: %q", got)
			}
			writeJSON(w, `{"response":{"items":[{"owner_id":-20,"id":32},{"owner_id":-20,"id":31,"processing":0,"type":"video"}]}}`)
		default:
			t.Error("unexpected video.get retry")
		}
	})
	log := &videoReadinessLog{Logger: client.log}
	client.log = log
	full := []string{"video-20_30", "video-20_31_key", "photo-20_7", "video-20_32"}

	ready, err := client.CheckCommentVideos(t.Context(), full, nil)
	if !errors.Is(err, ErrCommentVideosProcessing) ||
		!slices.Equal(ready, []string{"video-20_30_recovered", "video-20_31_key", "photo-20_7", "video-20_32"}) {
		t.Fatalf("first check: ready=%v err=%v", ready, err)
	}

	if len(log.warnings) != 2 ||
		!strings.Contains(log.warnings[0], "video_id 31 returned true processing 1 type video has_player true has_access_key true") ||
		!strings.Contains(log.warnings[1], "video_id 32 returned false processing <nil>") ||
		strings.Contains(strings.Join(log.warnings, "\n"), "private-fixture-key") ||
		strings.Contains(strings.Join(log.warnings, "\n"), "example.test") {
		t.Fatalf("unexpected readiness diagnostics: %v", log.warnings)
	}

	ready, err = client.CheckCommentVideos(t.Context(), ready, ready[:1])

	want := []string{"video-20_30_recovered", "video-20_31_key", "photo-20_7", "video-20_32"}
	if calls != 2 || err != nil || !slices.Equal(ready, want) {
		t.Fatalf("second check: calls=%d ready=%v err=%v", calls, ready, err)
	}
}

func TestPrepareCommentVideosUsesLastIdentifiedClipOnTimeout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first string
		want  error
	}{
		{"клип временно пропал", `{"owner_id":-20,"id":30,"type":"short_video","processing":1}`, ErrCommentShortVideosWaitExpired},
		{"обычное видео временно пропало", `{"owner_id":-20,"id":30,"type":"video","processing":1}`, ErrCommentVideosProcessing},
		{"чужой клип", `{"owner_id":-21,"id":30,"type":"short_video","processing":1}`, ErrCommentVideosProcessing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := NewClient(StaticToken("fixture"), ratelimiter.New(100), logger.NewLogger())
				calls := 0
				client.api.Client.Transport = photoTestTransport(func(*http.Request) (*http.Response, error) {
					calls++
					response := httptest.NewRecorder()
					items := ""
					if calls == 1 {
						items = tc.first
					}
					writeJSON(response, `{"response":{"items":[`+items+`]}}`)
					return response.Result(), nil
				})
				attachments := []string{"video-20_30_fixture"}

				got, err := client.resolveCommentVideos(t.Context(), attachments, nil, 5*time.Second)

				if err != tc.want || !slices.Equal(got, attachments) || calls != 3 {
					t.Fatalf("вложения %v, ошибка %v вместо %v, запросов %d", got, err, tc.want, calls)
				}
			})
		})
	}
}
