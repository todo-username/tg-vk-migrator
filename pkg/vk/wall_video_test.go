package vk

import (
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SevereCloud/vksdk/v3/api"
)

// Фрагмент ответа video.get для воспроизводимого клипа 456240483 с тестовыми идентификаторами.
const observedShortVideoFields = `"owner_id":-9,"id":42,"type":"short_video","response_type":"full","duration":5,
	"width":1080,"height":1920,"views":1,"local_views":1,"is_united_video":1,
	"privacy_view":{"category":"all","is_enabled":false,"owners":{}},
	"first_frame":[{"url":"https://vk.example/preview","width":1080,"height":1920}]`

func TestWallVideoDecodesObservedShortVideo(t *testing.T) {
	raw := []byte("{" + observedShortVideoFields + "}")
	var video wallVideo

	err := json.Unmarshal(raw, &video)

	if err != nil || video.ToAttachment() != "video-9_42" || video.Type != "short_video" ||
		video.LocalViews != 1 || video.Views != 1 || video.Duration != 5 || len(video.FirstFrame) != 1 ||
		video.Player != "" || wallVideoHasStream(video.Files) || video.CanPlay != nil {
		t.Fatalf("unexpected decoded clip: %+v, error: %v", video, err)
	}
}

func TestCheckWallVideoDistinguishesAPIResponses(t *testing.T) {
	const ref = "video-9_42_fixture"
	for _, tc := range []struct {
		name string
		body string
		want error
	}{
		{"ready", `{"response":{"items":[{"owner_id":-9,"id":42,"player":"https://vk.example/player","access_key":"new_key"}]}}`, nil},
		{"other owner", `{"response":{"items":[{"owner_id":9,"id":42,"player":"https://vk.example/player"}]}}`, errWallVideoAmbiguous},
		{"other video", `{"response":{"items":[{"owner_id":-9,"id":43,"is_deleted":1}]}}`, errWallVideoAmbiguous},
		{"missing", `{"response":{"items":[]}}`, ErrWallVideoMissing},
		{"missing items field", `{"response":{"count":0}}`, errWallVideoAmbiguous},
		{"deleted", `{"response":{"items":[{"owner_id":-9,"id":42,"is_deleted":1}]}}`, ErrWallVideoDeleted},
		{
			"deleted by restriction",
			`{"response":{"items":[{
				"owner_id":-9,"id":42,"duration":0,"content_restricted":1,"content_restricted_message":"Это видео удалено",
				"restriction":{"blur":0,"can_play":0,"can_preview":0,"disclaimer_type":0,"icon_name":"delete_outline",
					"offer_vkvideo":0,"text":"Это видео удалено","title":"Видео удалено"}
			}]}}`,
			ErrWallVideoDeleted,
		},
		{"deleted by restriction title", `{"response":{"items":[{"owner_id":-9,"id":42,"content_restricted":1,"restriction":{"title":"Видео удалено"}}]}}`, ErrWallVideoDeleted},
		{"restricted", `{"response":{"items":[{"owner_id":-9,"id":42,"can_play":0}]}}`, ErrWallVideoRestricted},
		{"content restriction", `{"response":{"items":[{"owner_id":-9,"id":42,"content_restricted":1,"restriction":{"title":"Возрастное ограничение"}}]}}`, ErrWallVideoRestricted},
		{"unexplained content restriction", `{"response":{"items":[{"owner_id":-9,"id":42,"duration":0,"content_restricted":1,"restriction":{"can_play":0}}]}}`, ErrWallVideoRestricted},
		{"ambiguous wording", `{"response":{"items":[{"owner_id":-9,"id":42,"content_restricted":1,"restriction":{"text":"Возможно, это видео удалено"}}]}}`, ErrWallVideoRestricted},
		{"conflicting restriction messages", `{"response":{"items":[{"owner_id":-9,"id":42,"content_restricted":1,"content_restricted_message":"Это видео удалено","restriction":{"title":"Видео удалено","text":"Ограничение по региону"}}]}}`, ErrWallVideoRestricted},
		{"conflicting playback permission", `{"response":{"items":[{"owner_id":-9,"id":42,"content_restricted":1,"restriction":{"text":"Это видео удалено","can_play":1}}]}}`, ErrWallVideoRestricted},
		{"conflicting playback source", `{"response":{"items":[{"owner_id":-9,"id":42,"content_restricted":1,"content_restricted_message":"Это видео удалено","files":{"hls":"https://vk.example/stream"}}]}}`, ErrWallVideoRestricted},
		{"conflicting processing state", `{"response":{"items":[{"owner_id":-9,"id":42,"content_restricted":1,"content_restricted_message":"Это видео удалено","processing":1}]}}`, ErrWallVideoRestricted},
		{"zero duration only", `{"response":{"items":[{"owner_id":-9,"id":42,"duration":0}]}}`, ErrWallVideoUnverified},
		{"processing", `{"response":{"items":[{"owner_id":-9,"id":42,"processing":1,"player":"https://vk.example/player"}]}}`, ErrWallVideoProcessing},
		{"converting", `{"response":{"items":[{"owner_id":-9,"id":42,"converting":1}]}}`, ErrWallVideoProcessing},
		{"preview only", `{"response":{"items":[{"owner_id":-9,"id":42,"photo_320":"https://vk.example/preview","duration":5}]}}`, ErrWallVideoUnverified},
		{"clip with recorded views but no playback signal", `{"response":{"items":[{` + observedShortVideoFields + `}]}}`, ErrWallVideoUnverified},
		{"clip with explicit playback permission", `{"response":{"items":[{` + observedShortVideoFields + `,"can_play":1,"access_key":"new_key"}]}}`, nil},
		{"clip with views and playback denied", `{"response":{"items":[{` + observedShortVideoFields + `,"can_play":0}]}}`, ErrWallVideoRestricted},
		{"clip with nested playback denial", `{"response":{"items":[{` + observedShortVideoFields + `,"restriction":{"can_play":0}}]}}`, ErrWallVideoRestricted},
		{"clip with conflicting nested restriction", `{"response":{"items":[{` + observedShortVideoFields + `,"restriction":{"can_play":1,"text":"Это видео удалено"}}]}}`, ErrWallVideoRestricted},
		{"clip with restriction message only", `{"response":{"items":[{` + observedShortVideoFields + `,"content_restricted_message":"Ограничение"}]}}`, ErrWallVideoRestricted},
		{"private clip without playback evidence", `{"response":{"items":[{` + observedShortVideoFields + `,"is_private":1}]}}`, ErrWallVideoRestricted},
		{"clip with views still processing", `{"response":{"items":[{` + observedShortVideoFields + `,"processing":1,"can_play":1}]}}`, ErrWallVideoProcessing},
		{"ambiguous clip identity", `{"response":{"items":[{` + observedShortVideoFields + `},{` + observedShortVideoFields + `}]}}`, errWallVideoAmbiguous},
		{"expired token", `{"error":{"error_code":5}}`, api.ErrAuth},
		{"access denied", `{"error":{"error_code":204}}`, api.ErrAccessVideo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/method/video.get" || r.FormValue("videos") != "-9_42_fixture" {
					t.Error("video.get lost the exact attachment owner, ID or key")
				}
				writeJSON(w, tc.body)
			})

			got, err := client.CheckWallVideo(t.Context(), ref, false)

			if !errors.Is(err, tc.want) || (tc.want == nil && got != "video-9_42_new_key") {
				t.Fatalf("check returned %q, %v, want %v", got, err, tc.want)
			}
		})
	}
}

func TestWaitWallVideoRetriesProcessingAndTemporaryFailure(t *testing.T) {
	var calls atomic.Int32
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			writeJSON(w, `{"error":{"error_code":10}}`)
		case 3:
			writeJSON(w, `{"response":{"items":[{"owner_id":-9,"id":42,"processing":1}]}}`)
		default:
			writeJSON(w, `{"response":{"items":[{"owner_id":-9,"id":42,"files":{"hls":"https://vk.example/stream"}}]}}`)
		}
	})

	got, err := client.waitWallVideo(t.Context(), "video-9_42", time.Second, time.Millisecond)

	if err != nil || got != "video-9_42" || calls.Load() != 4 {
		t.Fatalf("wait returned %q, %v after %d requests", got, err, calls.Load())
	}
}
