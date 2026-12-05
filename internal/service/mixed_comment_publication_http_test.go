package service

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/SevereCloud/vksdk/v3/api"
	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/vk"
)

func TestMixedCommentAlbumPublicationResumesFromSavedFirstPart(t *testing.T) {
	for _, mode := range []string{"exact IDs", "VK photo copies", "foreign photo", "reply visibility", "reply receipt lost", "reply rejected"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const groupID, postID = 243774281, 583
				usePhotoCopies := mode == "VK photo copies" || mode == "foreign photo"
				album := &domain.Comment{ID: 2, TelegramMessageID: 205, TelegramMediaThreadID: 100,
					TelegramAlbumIDs: []int{205, 206, 207, 208, 209}, TelegramHeader: "Author", Text: "Caption",
					VKAttachment: "photo1099472842_456244480,photo1099472842_456244481,photo1099472842_456244482,photo1099472842_456244483,video-243774281_456239302"}
				reply := &domain.Comment{ID: 3, TelegramMessageID: 210, TelegramReplyToID: 207, TelegramMediaThreadID: 100,
					TelegramAlbumIDs: []int{210, 211, 212, 213, 214}, TelegramHeader: "Other → Author", Text: "Reply",
					VKAttachment: "photo1099472842_11,video-243774281_43,photo1099472842_12,photo1099472842_13,photo1099472842_14"}
				nested := &domain.Comment{ID: 4, TelegramMessageID: 215, TelegramReplyToID: 211, TelegramMediaThreadID: 100,
					TelegramAlbumIDs: []int{215, 216, 217}, TelegramHeader: "Third → Other",
					VKAttachment: "photo1099472842_21,photo1099472842_22,photo1099472842_23"}
				later := &domain.Comment{ID: 5, TelegramMessageID: 218, Text: "Later"}
				rows := []*domain.Comment{
					{ID: 1, TelegramMessageID: 204, Status: domain.StatusCompleted, VKCommentIDs: []int64{584}},
					album, reply, nested, later,
				}
				repo := publicationRepo(t, rows)
				repo.SaveAttachmentFunc = func(context.Context, int64, string) error {
					t.Fatal("rewrote already saved attachments")
					return nil
				}
				type part struct {
					id, parent  string
					row         *domain.Comment
					index       int
					text, media string
				}
				want := []part{
					{"586", "", album, 0, "Author\nCaption", "photo1099472842_456244480,photo1099472842_456244481"},
					{"587", "", album, 1, "Author", "photo1099472842_456244482,photo1099472842_456244483"},
					{"588", "", album, 2, "Author", "video-243774281_456239302"},
					{"589", "588", reply, 0, "Other → Author\nReply", "photo1099472842_11,video-243774281_43"},
					{"590", "588", reply, 1, "Other → Author", "photo1099472842_12,photo1099472842_13"},
					{"591", "588", reply, 2, "Other → Author", "photo1099472842_14"},
					{"592", "591", nested, 0, "Third → Other", "photo1099472842_21,photo1099472842_22"},
					{"593", "591", nested, 1, "Third → Other", "photo1099472842_23"},
					{"594", "", later, 0, "Later", ""},
				}
				// Assign distinct content to each source and give its VK copy a different ID.
				photoContent := make(map[string]uint8)
				copies := make(map[string]string)
				for _, expected := range want {
					for _, att := range strings.Split(expected.media, ",") {
						source, ok := strings.CutPrefix(att, "photo")
						if !ok {
							continue
						}
						pixel := uint8(len(copies) + 1)
						copyID := fmt.Sprintf("-%d_%d", groupID, 457239388+int(pixel))
						copies[att] = "photo" + copyID
						photoContent[source], photoContent[copyID] = pixel, pixel
					}
				}
				if mode == "foreign photo" {
					photoContent["-243774281_457239390"] = 255
				}
				published := make(map[string]part)
				var creates, reads []string
				replyRejections := 0
				visible := false
				transport := http.DefaultTransport
				defer func() { http.DefaultTransport = transport }()
				http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Host == "sun9-1.userapi.com" {
						key := strings.TrimPrefix(r.URL.Path, "/")
						pixel, ok := photoContent[key]
						if !ok || r.Header.Get("Authorization") != "" {
							t.Fatalf("unexpected CDN request for %q", key)
						}
						img := image.NewRGBA(image.Rect(0, 0, 1024, 512))
						img.SetRGBA(0, 0, color.RGBA{R: pixel, A: 255})
						w.Header().Set("Content-Type", "image/png")
						if err := png.Encode(w, img); err != nil {
							t.Fatal(err)
						}
						return
					}
					respond := func(data any) { publicationJSON(t, w, map[string]any{"response": data}) }
					switch r.URL.Path {
					case "/method/wall.createComment":
						if len(creates) >= len(want) {
							t.Fatalf("extra publication: %v", r.Form)
						}
						part := want[len(creates)]
						guid := commentPublicationGUID(groupID, postID, part.row) + "_" + strconv.Itoa(part.index)
						for key, expected := range map[string]string{
							"guid": guid, "owner_id": "-243774281", "post_id": "583", "from_group": "243774281",
							"reply_to_comment": part.parent, "message": part.text, "attachments": part.media,
						} {
							if got := r.FormValue(key); got != expected {
								t.Errorf("part %s %s = %q, want %q", part.id, key, got, expected)
							}
						}
						rejectReply := mode == "reply rejected" ||
							(mode == "reply visibility" || mode == "reply receipt lost") && replyRejections == 0
						if part.id == "589" && rejectReply {
							if !slices.Contains(reads, "588") || album.Status != domain.StatusCompleted {
								t.Fatal("reply attempted before the last album part was verified and completed")
							}
							replyRejections++
							publicationJSON(t, w, map[string]any{"error": map[string]any{
								"error_code": 100, "error_msg": "invalid reply_to_comment",
							}})
							return
						}
						creates = append(creates, part.id)
						published[part.id] = part
						id, _ := strconv.Atoi(part.id)
						if mode == "reply receipt lost" && part.id == "589" {
							respond(map[string]int{})
							return
						}
						respond(map[string]int{"comment_id": id})
					case "/method/photos.getById":
						if !usePhotoCopies || r.FormValue("photo_sizes") != "1" {
							t.Fatalf("unexpected photo lookup: %v", r.Form)
						}
						var photos []map[string]any
						for _, key := range strings.Split(r.FormValue("photos"), ",") {
							if _, ok := photoContent[key]; !ok {
								t.Fatalf("unexpected photo lookup %q", key)
							}
							fields := publicationAttachments(t, "photo"+key)[0]["photo"].(map[string]int)
							photos = append(photos, map[string]any{"owner_id": fields["owner_id"], "id": fields["id"],
								"sizes": []map[string]any{{"url": "https://sun9-1.userapi.com/" + key,
									"width": 1024, "height": 512, "type": "w"}}})
						}
						slices.Reverse(photos)
						respond(photos)
					case "/method/wall.getComment":
						id := r.FormValue("comment_id")
						part, ok := published[id]
						if !ok || r.FormValue("owner_id") != "-243774281" {
							t.Fatalf("unexpected comment lookup %q with owner %q", id, r.FormValue("owner_id"))
						}
						reads = append(reads, id)
						media := part.media
						if id == "586" && !visible {
							media = ""
						} else if usePhotoCopies {
							slots := strings.Split(media, ",")
							for i, att := range slots {
								if copyID, ok := copies[att]; ok {
									slots[i] = copyID
								}
							}
							media = strings.Join(slots, ",")
						}
						attachments := publicationAttachments(t, media)
						for _, att := range attachments {
							if photo, ok := att["photo"].(map[string]int); ok && photo["owner_id"] == -groupID {
								photo["album_id"] = -8
							}
						}
						idNumber, _ := strconv.Atoi(id)
						respond(map[string]any{"items": []map[string]any{{
							"id": idNumber, "post_id": postID, "owner_id": -groupID,
							"from_id": -groupID, "text": part.text, "attachments": attachments,
						}}})
					case "/method/video.get":
						id := strings.TrimPrefix(r.FormValue("videos"), "-243774281_")
						if id != "456239302" && id != "43" {
							t.Fatalf("unexpected video identity %q", id)
						}
						idNumber, _ := strconv.Atoi(id)
						respond(map[string]any{"items": []map[string]int{{"owner_id": -groupID, "id": idNumber}}})
					default:
						t.Fatalf("unexpected VK request, including an edit or repeated upload: %s", r.URL.Path)
					}
				})
				post := &domain.Post{ID: 22, VKGroupID: groupID, VKPostID: postID}
				log := &audioUploadLog{}
				run := func() error {
					svc := &MigrationService{tgClient: &MockTGClient{}, commentRepo: repo,
						cfg: &config.Config{RetryMaxAttempts: 5, RetryInitialDelay: 1}, log: log,
						vkClient: vk.NewClient(vk.StaticToken("fixture"), ratelimiter.New(100), log)}
					return svc.migrateComments(t.Context(), post, postID, false, false)
				}

				err := run()

				if !errors.Is(err, vk.ErrCommentAttachmentsMissing) || !slices.Equal(creates, []string{"586"}) ||
					!slices.Equal(album.VKCommentIDs, []int64{586}) || album.VKPublicationPending ||
					album.Status == domain.StatusCompleted || len(reads) < 2 {
					t.Fatalf("after inconclusive verification: err=%v creates=%v reads=%v album=%+v", err, creates, reads, album)
				}

				visible = true
				reads = nil
				err = run()

				if mode == "foreign photo" {
					if strings.Contains(log.messages.String(), "VK comment photo copy verified") {
						t.Fatal("logged a verified copy for a part with a foreign photo")
					}
					if !errors.Is(err, vk.ErrCommentPhotoUnverified) || !strings.Contains(err.Error(), "unexpected attachments") ||
						!slices.Equal(creates, []string{"586"}) || !slices.Equal(reads, []string{"586"}) ||
						album.Status == domain.StatusCompleted {
						t.Fatalf("foreign attachment: err=%v creates=%v reads=%v album=%+v", err, creates, reads, album)
					}
					return
				}
				if mode == "reply rejected" {
					wantCreates := []string{"586", "587", "588"}
					if !errors.Is(err, api.ErrParam) || replyRejections != 4 ||
						reply.VKPublicationPending || len(reply.VKCommentIDs) != 0 ||
						reply.Status == domain.StatusCompleted ||
						!slices.Equal(creates, wantCreates) || !slices.Equal(reads, wantCreates) {
						t.Fatalf("exhausted reply: err=%v rejections=%d creates=%v reads=%v reply=%+v",
							err, replyRejections, creates, reads, reply)
					}
					return
				}
				if mode == "reply receipt lost" {
					wantCreates := []string{"586", "587", "588", "589"}
					if err == nil || !strings.Contains(err.Error(), "no published comment ID") ||
						!reply.VKPublicationPending || len(reply.VKCommentIDs) != 0 ||
						!slices.Equal(creates, wantCreates) || !slices.Equal(reads, wantCreates[:3]) {
						t.Fatalf("lost reply receipt: err=%v creates=%v reads=%v reply=%+v", err, creates, reads, reply)
					}

					err = run()

					if err == nil || !strings.Contains(err.Error(), "unresolved VK publication") ||
						!reply.VKPublicationPending || !slices.Equal(creates, wantCreates) {
						t.Fatalf("restart after unknown reply: err=%v creates=%v reply=%+v", err, creates, reply)
					}
					return
				}
				wantIDs := []string{"586", "587", "588", "589", "590", "591", "592", "593", "594"}
				if err != nil || !slices.Equal(creates, wantIDs) || !slices.Equal(reads, wantIDs) {
					t.Fatalf("resumed album: err=%v creates=%v reads=%v", err, creates, reads)
				}
				if mode == "VK photo copies" {
					for source, copied := range copies {
						if !strings.Contains(log.messages.String(), "source_photo "+source+" published_photo "+copied) {
							t.Errorf("no record of verified mapping %s → %s", source, copied)
						}
					}
				}
				for i, ids := range [][]int64{{584}, {586, 587, 588}, {589, 590, 591}, {592, 593}, {594}} {
					if rows[i].Status != domain.StatusCompleted || rows[i].VKPublicationPending || !slices.Equal(rows[i].VKCommentIDs, ids) {
						t.Errorf("comment %d: %+v", i, rows[i])
					}
				}
			})
		})
	}
}
