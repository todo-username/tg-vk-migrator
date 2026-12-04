package vk

import (
	"net/http"
	"slices"
	"testing"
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
