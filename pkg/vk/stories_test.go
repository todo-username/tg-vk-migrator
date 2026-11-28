package vk

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

func TestUploadAndPublishStory(t *testing.T) {
	for _, tc := range []struct {
		name, method, field, file, response string
		video                               bool
	}{
		{"photo", "stories.getPhotoUploadServer", "file", "story.jpg", `{"response":{"upload_result":"receipt"}}`, false},
		{"video", "stories.getVideoUploadServer", "video_file", "story.mp4", `{"upload_result":"receipt"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/method/" + tc.method:
					if r.FormValue("group_id") != "10" {
						t.Error("wrong target group")
					}
					if got := r.FormValue("add_to_news"); got != "1" {
						t.Errorf("add_to_news = %q, want 1", got)
					}
					writeJSON(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload"}}`, r.Host))
				case "/upload":
					f, header, err := r.FormFile(tc.field)
					if err != nil {
						t.Errorf("story upload: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					f.Close()
					if header.Filename != tc.file {
						t.Errorf("filename = %s, want %s", header.Filename, tc.file)
					}
					writeJSON(w, tc.response)
				case "/method/stories.save":
					if r.FormValue("upload_results") != "receipt" {
						t.Error("wrong upload result")
					}
					writeJSON(w, `{"response":{"count":1,"items":[{"id":42,"owner_id":-10}]}}`)
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			ctx := context.Background()
			receipt, err := client.UploadStoryMedia(ctx, 10, []byte("media"), tc.video)
			if err != nil {
				t.Fatal(err)
			}
			id, err := client.PublishStory(ctx, 10, receipt)
			if err != nil || id != 42 {
				t.Fatalf("story ID = %d, error = %v", id, err)
			}
		})
	}
}
