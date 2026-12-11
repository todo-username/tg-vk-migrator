package vk

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestRestoreWallPhotoOrderPreservesExistingPost(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprint(conflict), func(t *testing.T) {
			const first = `{"type":"photo","photo":{"owner_id":9,"id":21,"access_key":"key"}}`
			const middle = `{"type":"photo","photo":{"owner_id":9,"id":22}}`
			const last = `{"type":"photo","photo":{"owner_id":9,"id":23}}`
			visible := first + "," + last
			if conflict {
				visible = last + "," + first
			}
			edits := 0
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/method/wall.getById":
					writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":99,"owner_id":-9,"text":"caption","attachments":[%s]}]}}`, visible))
				case "/method/wall.edit":
					edits++
					if r.FormValue("owner_id") != "-9" || r.FormValue("post_id") != "99" || r.FormValue("message") != "caption" ||
						r.FormValue("attachments") != "photo9_21_key,photo9_22,photo9_23" || r.FormValue("primary_attachments_mode") != "carousel" {
						t.Error("wall edit did not preserve the text, target, key or layout")
					}
					visible = first + "," + middle + "," + last
					writeJSON(w, `{"response":{"post_id":99}}`)
				default:
					t.Errorf("unexpected method %s", r.URL.Path)
				}
			})
			previous := []string{"photo9_21", "photo9_23"}
			desired := []string{"photo9_21", "photo9_22", "photo9_23"}

			err := client.RestoreWallPhotoOrder(t.Context(), 9, 99, true, previous, desired)

			if conflict {
				if !errors.Is(err, ErrLinkRepairConflict) || edits != 0 {
					t.Fatalf("conflicting order: edits=%d err=%v", edits, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := client.RestoreWallPhotoOrder(t.Context(), 9, 99, true, previous, desired); err != nil || edits != 1 {
				t.Fatalf("replayed edit: edits=%d err=%v", edits, err)
			}
		})
	}
}
