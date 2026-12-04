package vk

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/pkg/logger"
)

func TestCheckCommentVideosPreservesKeyAndMatchesReturnedID(t *testing.T) {
	client := newTestClient(t, StaticToken("token"), func(w http.ResponseWriter, r *http.Request) {
		if got := r.FormValue("videos"); got != "-20_30_key,21_31" {
			t.Errorf("videos = %q", got)
		}
		writeJSON(w, `{"response":{"items":[{"owner_id":-20,"id":30,"type":"short_video"},{"owner_id":21,"id":31,"player":"https://example.test/player"}]}}`)
	})
	attachments := []string{"photo-20_7", "video-20_30_key", "video21_31"}

	got, links, err := client.CheckCommentVideos(t.Context(), attachments, nil)

	if err != nil || links != "" || !slices.Equal(got, attachments) {
		t.Fatalf("attachments = %v, links = %q, err = %v", got, links, err)
	}
}

func TestCheckCommentVideosRejectsMalformedIDBeforeCallingVK(t *testing.T) {
	client := newTestClient(t, StaticToken("token"), func(w http.ResponseWriter, r *http.Request) {
		t.Error("malformed attachment reached VK")
		writeJSON(w, `{"response":{"items":[]}}`)
	})

	_, _, err := client.CheckCommentVideos(t.Context(), []string{"video--20_30"}, nil)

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

	ready, links, err := client.CheckCommentVideos(t.Context(), full, nil)
	if err != nil || !slices.Equal(ready, []string{"video-20_30_recovered", "photo-20_7"}) ||
		links != "https://vk.ru/video-20_31_key\nhttps://vk.ru/video-20_32" {
		t.Fatalf("first check: ready=%v links=%q err=%v", ready, links, err)
	}

	if len(log.warnings) != 2 ||
		!strings.Contains(log.warnings[0], "video_id 31 returned true processing 1 type video has_player true has_access_key true") ||
		!strings.Contains(log.warnings[1], "video_id 32 returned false processing <nil>") ||
		strings.Contains(strings.Join(log.warnings, "\n"), "private-fixture-key") ||
		strings.Contains(strings.Join(log.warnings, "\n"), "example.test") {
		t.Fatalf("unexpected readiness diagnostics: %v", log.warnings)
	}

	ready, links, err = client.CheckCommentVideos(t.Context(), full, ready)

	want := []string{"video-20_30_recovered", "video-20_31_key", "photo-20_7", "video-20_32"}
	if calls != 2 || err != nil || links != "" || !slices.Equal(ready, want) {
		t.Fatalf("second check: calls=%d ready=%v links=%q err=%v", calls, ready, links, err)
	}
}
