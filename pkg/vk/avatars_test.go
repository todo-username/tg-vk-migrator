package vk

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

func TestAvatarUploadTargetsGroupAndChat(t *testing.T) {
	for _, tc := range []struct {
		name, get, targetParam, target, fieldName, uploadResponse, save, saveParam, saveValue, saveResponse string
	}{
		{"group", "photos.getOwnerPhotoUploadServer", "owner_id", "-10", "photo",
			`{"server":1,"photo":"picture","hash":"digest"}`, "photos.saveOwnerPhoto", "hash", "digest",
			`{"response":{"saved":1}}`},
		{"chat", "photos.getChatUploadServer", "chat_id", "10", "file",
			`{"response":"chat-image-token"}`, "messages.setChatPhoto", "file", "chat-image-token",
			`{"response":{"message_id":7,"chat":{"id":10}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, StaticToken("user-token"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/method/" + tc.get:
					if r.FormValue(tc.targetParam) != tc.target {
						t.Errorf("unexpected target %q", r.FormValue(tc.targetParam))
					}
					writeJSON(w, fmt.Sprintf(`{"response":{"upload_url":"http://%s/upload"}}`, r.Host))
				case "/upload":
					f, header, err := r.FormFile(tc.fieldName)
					if err != nil {
						t.Error(err)
						return
					}
					f.Close()
					if header.Filename != "avatar.jpg" {
						t.Errorf("unexpected filename %q", header.Filename)
					}
					writeJSON(w, tc.uploadResponse)
				case "/method/" + tc.save:
					if r.FormValue(tc.saveParam) != tc.saveValue {
						t.Errorf("unexpected upload receipt %q", r.FormValue(tc.saveParam))
					}
					writeJSON(w, tc.saveResponse)
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			})
			set := c.SetGroupAvatar
			if tc.name == "chat" {
				set = c.SetChatAvatar
			}
			if err := set(context.Background(), 10, []byte("image")); err != nil {
				t.Fatal(err)
			}
		})
	}
}
