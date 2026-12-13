package vk

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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

// Квитанция загрузки и опубликованная копия первой фотографии альбома 1287.
func TestRestoreWallPhotoOrderPublishedCopy(t *testing.T) {
	for _, outcome := range []string{"copy", "different", "changed_after_edit", "reply", "text", "manual"} {
		t.Run(outcome, func(t *testing.T) {
			original, different := repairTestPhoto(t, 1), repairTestPhoto(t, 2)
			previous := []string{"photo1099472842_456246595", "video-236346904_7"}
			desired := []string{previous[0], "photo1099472842_8", previous[1]}
			edits := 0
			copyID := 457240861
			published := original
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/method/photos.getById":
					if outcome == "manual" {
						writeJSON(w, `{"response":[]}`)

						return
					}

					if r.FormValue("photos") != "1099472842_456246595" {
						t.Error("unexpected photo lookup")
					}

					writeJSON(w, `{"response":[{"owner_id":1099472842,"id":456246595,"sizes":[
						{"width":1024,"height":512,"url":"https://cdn.userapi.com/original"}]}]}`)
				case "/method/wall.getById":
					middle, text, reply := "", "caption", 12
					if edits > 0 {
						middle = `{"type":"photo","photo":{"owner_id":1099472842,"id":8}},`
						if outcome == "reply" {
							reply++
						}
						if outcome == "text" {
							text = "changed"
						}
					}

					writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":1287,"owner_id":-236346904,"from_id":-236346904,
						"text":%q,"reply_post_id":%d,"attachments":[{"type":"photo","photo":{"owner_id":-236346904,
						"id":%d,"album_id":-7,"access_key":"current","sizes":[{"width":1024,"height":512,
						"url":"https://cdn.userapi.com/copy"}]}},%s{"type":"video","video":{"owner_id":-236346904,"id":7}}]}]}}`,
						text, reply, copyID, middle))
				case "/method/wall.edit":
					edits++
					if outcome != "manual" {
						copyID++
					}
					if r.FormValue("attachments") != "photo-236346904_457240861_current,photo1099472842_8,video-236346904_7" {
						t.Error("unexpected album order or access key")
					}

					writeJSON(w, `{"response":{"post_id":1287}}`)
				default:
					t.Errorf("unexpected method %s", r.URL.Path)
				}
			})
			client.httpClient = &http.Client{Transport: photoTestTransport(func(req *http.Request) (*http.Response, error) {
				data := published
				if req.URL.Path == "/copy" && (outcome == "different" || outcome == "changed_after_edit" && edits > 0) {
					data = different
				}

				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})}

			if outcome == "manual" {
				review := &AlbumPhotoReview{Media: 2452, Message: 2586, Position: 1}
				ctx := WithAlbumPhotoReview(t.Context(), review)
				restore := func(list []string) error {
					return client.RestoreWallPhotoOrder(ctx, 236346904, 1287, true, previous, list)
				}
				if err := restore(nil); err != nil || edits != 0 || len(review.Copies) != 1 ||
					review.Copies[0] != "1: photo1099472842_456246595 -> photo-236346904_457240861" || review.State == "" {
					t.Fatalf("preview: edits=%d err=%v", edits, err)
				}
				review.Confirmation = review.State

				copyID++
				stale := restore(desired)
				copyID--
				review.Media++
				wrongTarget := restore(nil)
				review.Media--
				published = different
				changed := restore(nil)
				published = original
				before := restore(nil)
				applied := restore(desired)
				replayed := restore(desired)
				wrongPhoto := restore([]string{previous[0], "photo1099472842_9", previous[1]})

				if changed == nil || !errors.Is(wrongPhoto, ErrLinkRepairStateConflict) {
					t.Fatalf("changed content=%v wrong restored photo=%v", changed, wrongPhoto)
				}
				if stale == nil || wrongTarget == nil || before != nil || applied != nil || replayed != nil || edits != 1 {
					t.Fatalf("stale=%v target=%v before=%v apply=%v replay=%v edits=%d", stale, wrongTarget, before, applied, replayed, edits)
				}

				return
			}

			err := client.RestoreWallPhotoOrder(t.Context(), 236346904, 1287, true, previous, desired)

			if outcome == "copy" {
				if err != nil || client.RestoreWallPhotoOrder(t.Context(), 236346904, 1287, true, previous, desired) != nil || edits != 1 {
					t.Fatalf("edits=%d err=%v", edits, err)
				}

				return
			}

			if !errors.Is(err, ErrLinkRepairConflict) || outcome == "different" && edits != 0 || outcome != "different" && edits != 1 {
				t.Fatalf("edits=%d err=%v", edits, err)
			}
		})
	}
}
