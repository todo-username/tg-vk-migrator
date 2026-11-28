package vk

import (
	"net/http"
	"testing"
)

func TestCreatePostAttachmentLayout(t *testing.T) {
	for _, tc := range []struct {
		name        string
		attachments []string
		carousel    bool
		want        string
	}{
		{name: "default grid", attachments: []string{"photo-10_1", "photo-10_2"}, want: "grid"},
		{name: "explicit carousel", attachments: []string{"photo-10_1", "video-10_2"}, carousel: true, want: "carousel"},
		{name: "one visual attachment", attachments: []string{"photo-10_1", "doc-10_2"}, carousel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/method/wall.post" || r.FormValue("owner_id") != "-10" {
					t.Errorf("unexpected wall.post request: %s, owner %q", r.URL.Path, r.FormValue("owner_id"))
				}
				if got := r.FormValue("primary_attachments_mode"); got != tc.want {
					t.Errorf("primary_attachments_mode = %q, want %q", got, tc.want)
				}
				writeJSON(w, `{"response":{"post_id":42}}`)
			})
			id, err := client.CreatePost(t.Context(), 10, "", tc.attachments, "guid", tc.carousel)
			if err != nil || id != 42 {
				t.Fatalf("post ID = %d, error = %v", id, err)
			}
		})
	}
}

func TestEditPostPreservesAttachmentsAndLayout(t *testing.T) {
	client := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.edit" || r.FormValue("owner_id") != "-10" || r.FormValue("post_id") != "42" {
			t.Errorf("unexpected wall.edit target: %s, %q, %q", r.URL.Path, r.FormValue("owner_id"), r.FormValue("post_id"))
		}
		if got := r.FormValue("message"); got != "ссылка (https://vk.ru/wall-10_43)" {
			t.Errorf("message = %q", got)
		}
		if got := r.FormValue("attachments"); got != "photo-10_1,photo-10_2,poll-10_99" {
			t.Errorf("attachments = %q", got)
		}
		if got := r.FormValue("primary_attachments_mode"); got != "carousel" {
			t.Errorf("primary_attachments_mode = %q", got)
		}
		writeJSON(w, `{"response":{"post_id":42}}`)
	})
	attachments := []string{"photo-10_1", "photo-10_2", "poll-10_99"}
	if err := client.EditPostText(t.Context(), 10, 42, "ссылка (https://vk.ru/wall-10_43)", attachments, true); err != nil {
		t.Fatal(err)
	}
}
