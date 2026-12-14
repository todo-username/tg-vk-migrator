package vk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/internal/domain"
)

func TestRepairPublishedCommentTextChecksDryRunAndPreservesReply(t *testing.T) {
	const original = "Ответ на элемент №10 альбома публикации: https://t.me/fixture_channel1/601?single"
	const updated = "Ответ на элемент №10 альбома публикации: https://vk.ru/wall-900000001_201"
	text := original
	key := "p"
	parent, edits := 12, 0
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/wall.getComment":
			writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":202,"post_id":201,"owner_id":-900000001,
				"text":%q,"reply_to_comment":%d,"parents_stack":[12],"attachments":[
				{"type":"photo","photo":{"owner_id":-900000001,"id":5,"access_key":%q}},
				{"type":"doc","doc":{"owner_id":-900000001,"id":6}}]}]}}`, text, parent, key))
		case "/method/wall.editComment":
			edits++
			if r.FormValue("owner_id") != "-900000001" || r.FormValue("comment_id") != "202" ||
				r.FormValue("message") != updated || r.FormValue("attachments") != "photo-900000001_5_rotated,doc-900000001_6" ||
				r.FormValue("reply_to_comment") != "" {
				t.Error("edit did not preserve the record or ordered attachments")
			}
			text = updated
			writeJSON(w, `{"response":1}`)
		default:
			t.Errorf("unexpected VK method: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	run := func(expected, state string, apply bool) (string, bool, error) {
		return client.RepairPublishedText(t.Context(), 900000001, 201, 202, expected, updated, state, false, apply)
	}
	if _, _, err := run("different text", "", false); err == nil {
		t.Fatal("dry-run accepted unexpected source text")
	}
	state, changed, err := run(original, "", false)
	if err != nil || state == "" || !changed || edits != 0 {
		t.Fatalf("dry-run: state=%q changed=%t edits=%d error=%v", state, changed, edits, err)
	}

	key = "rotated"
	rotated, _, keyErr := run(original, state, false)

	if keyErr != nil || rotated != state || edits != 0 {
		t.Fatalf("changed access key: edits=%d error=%v", edits, keyErr)
	}
	parent = 13
	if _, _, err := run(original, state, true); err == nil || edits != 0 {
		t.Fatalf("changed native reply was not rejected: edits=%d error=%v", edits, err)
	}
	parent = 12

	if _, changed, err := run(original, state, true); err != nil || !changed || edits != 1 {
		t.Fatalf("apply: changed=%t edits=%d error=%v", changed, edits, err)
	}
	if _, changed, err := run(original, state, true); err != nil || changed || edits != 1 {
		t.Fatalf("repeat apply: changed=%t edits=%d error=%v", changed, edits, err)
	}
}

func TestRepairPublishedPostTextPreservesAttachmentsAndLayout(t *testing.T) {
	const original = "https://t.me/fixture_channel1/601?single"
	const updated = "https://vk.ru/wall-900000001_201"
	text := original
	edits := 0
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/wall.getById":
			writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":201,"owner_id":-900000001,"text":%q,"attachments":[
				{"type":"photo","photo":{"owner_id":-900000001,"id":5}},
				{"type":"video","video":{"owner_id":-900000001,"id":6,"access_key":"v"}}]}]}}`, text))
		case "/method/wall.edit":
			edits++
			if r.FormValue("owner_id") != "-900000001" || r.FormValue("post_id") != "201" || r.FormValue("message") != updated ||
				r.FormValue("attachments") != "photo-900000001_5,video-900000001_6_v" || r.FormValue("primary_attachments_mode") != "carousel" {
				t.Error("edit did not preserve post identity, attachments or layout")
			}
			text = updated
			writeJSON(w, `{"response":{"post_id":201}}`)
		default:
			t.Errorf("unexpected VK method: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	state, changed, err := client.RepairPublishedText(t.Context(), 900000001, 201, 0, original, updated, "", true, false)
	if err != nil || !changed || edits != 0 {
		t.Fatalf("dry-run: changed=%t edits=%d error=%v", changed, edits, err)
	}
	if _, changed, err := client.RepairPublishedText(t.Context(), 900000001, 201, 0, original, updated, state, true, true); err != nil ||
		!changed || edits != 1 {
		t.Fatalf("apply: changed=%t edits=%d error=%v", changed, edits, err)
	}
}

// Фиксируем поведение старых планов при изменении только ключа доступа документа.
func TestRepairPublishedDocumentKeyConflict(t *testing.T) {
	key, edits := "", 0
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.getComment" {
			edits++
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":202,"post_id":201,"owner_id":-9,
			"text":"Автор","reply_to_comment":12,"parents_stack":[11],"attachments":[
			{"type":"doc","doc":{"owner_id":-9,"id":6,"access_key":%q}}]}]}}`, key))
	})
	run := func(state string, apply bool) (string, bool, error) {
		return client.RepairPublishedText(t.Context(), 9, 201, 202, "Автор", "Адресат", state, false, apply)
	}
	state, _, err := run("", false)
	if err != nil || state == "" {
		t.Fatalf("dry-run: %v", err)
	}
	legacy := linkRepairSnapshot{reply: 12, parents: []int{11}, attachments: []string{"doc-9_6"}}
	old := legacy.state(9, 201, 202, "Автор", "Адресат", false)
	key = "fixture"

	current, _, previewErr := run(state, false)
	_, _, err = run(old, true)

	if current != state || previewErr != nil || !errors.Is(err, ErrLinkRepairStateConflict) || edits != 0 {
		t.Fatalf("edits=%d error=%v", edits, err)
	}
}

// Без доказательств содержимого новый ID не позволяет подтвердить результат.
func TestRepairPublishedPhotoCopyAfterEdit(t *testing.T) {
	for _, commentID := range []int64{0, 202} {
		t.Run(fmt.Sprint(commentID), func(t *testing.T) {
			text, photoID, edits := "Автор", 5, 0
			read, edit, id := "/method/wall.getById", "/method/wall.edit", 201
			if commentID != 0 {
				read, edit, id = "/method/wall.getComment", "/method/wall.editComment", 202
			}
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case read:
					writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":%d,"post_id":201,"owner_id":-9,
						"text":%q,"attachments":[{"type":"photo","photo":{"owner_id":-9,"id":%d}}]}]}}`, id, text, photoID))
				case edit:
					edits++
					text, photoID = r.FormValue("message"), 6
					if commentID == 0 {
						writeJSON(w, `{"response":{"post_id":201}}`)
					} else {
						writeJSON(w, `{"response":1}`)
					}
				default:
					t.Errorf("unexpected method %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			run := func(state string, apply bool) (string, bool, error) {
				return client.RepairPublishedText(t.Context(), 9, 201, commentID, "Автор", "Адресат", state, false, apply)
			}
			state, _, err := run("", false)
			if err != nil || state == "" {
				t.Fatalf("dry-run: %v", err)
			}

			_, _, applyErr := run(state, true)
			_, _, retryErr := run(state, true)

			if applyErr == nil || !errors.Is(retryErr, ErrLinkRepairStateConflict) || edits != 1 || text != "Адресат" {
				t.Fatalf("edits=%d apply=%v retry=%v", edits, applyErr, retryErr)
			}
		})
	}
}

func TestPreviewCommentRepair(t *testing.T) {
	text, edits := "Автор", 0
	photoID := 30
	original := repairTestPhoto(t, 1)
	receipt := domain.CommentPhotoReceipt{FullSize: []domain.PhotoFingerprint{photoFingerprint(t.Context(), original, 0, 0)}}
	ctx := WithCommentPhotoReceipts(t.Context(), map[string]domain.CommentPhotoReceipt{"photo7_17": receipt})
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/wall.getComment":
			writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":202,"post_id":201,"owner_id":-9,"from_id":-9,
				"text":%q,"reply_to_comment":12,"parents_stack":[11],"attachments":[{"type":"photo",
				"photo":{"owner_id":-9,"id":%d,"album_id":-8,"access_key":"private_key",
				"sizes":[{"width":1024,"height":512,"url":"https://cdn.userapi.com/test"}]}}]}]}}`, text, photoID))
		case "/method/wall.editComment":
			if r.FormValue("attachments") != "photo-9_30_private_key" {
				t.Error("expected current attachment")
			}

			edits++
			text, photoID = r.FormValue("message"), 31
			writeJSON(w, `{"response":1}`)
		default:
			t.Errorf("unexpected method %s", r.URL.Path)
		}
	})
	client.httpClient = &http.Client{Transport: photoTestTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(original))}, nil
	})}
	preview := func(reply, parent int) (string, bool, error) {
		return client.PreviewCommentRepair(ctx, 9, 201, 202, "Автор", "Адресат", "photo7_17", reply, []int{parent}, false)
	}
	state, changed, err := preview(12, 11)
	if err != nil || !changed || strings.Contains(state, "private") || edits != 0 {
		t.Fatalf("preview: changed=%t edits=%d err=%v", changed, edits, err)
	}

	_, _, replyErr := preview(13, 11)
	_, _, parentErr := preview(12, 12)
	_, applied, applyErr := client.RepairPublishedText(ctx, 9, 201, 202, "Автор", "Адресат", state, false, true)
	_, repeated, repeatErr := client.RepairPublishedText(ctx, 9, 201, 202, "Автор", "Адресат", state, false, true)

	if !errors.Is(replyErr, ErrLinkRepairStateConflict) || !errors.Is(parentErr, ErrLinkRepairStateConflict) ||
		applyErr != nil || !applied || repeatErr != nil || repeated || edits != 1 {
		t.Fatalf("reply=%v parents=%v apply=%v repeat=%v edits=%d", replyErr, parentErr, applyErr, repeatErr, edits)
	}
}

func TestHistoricalCommentEditability(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		allowed     bool
	}{
		{"missing", "", false},
		{"zero", `"can_edit":0,`, false},
		{"false", `"can_edit":false,`, false},
		{"one", `"can_edit":1,`, true},
		{"true", `"can_edit":true,`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waits, finishes := 0, 0
			ctx := WithHistoricalCommentEditability(t.Context())
			ctx = WithWallEditCheckpoint(ctx, WallEditState{Method: "wall.editComment"}, "", func(WallEditState) error {
				return nil
			})
			ctx = WithHistoricalEditPacing(ctx, func(context.Context) error {
				waits++

				return nil
			}, func() { finishes++ })
			text, field, edits := "old", `"can_edit":1,`, 0
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/method/wall.getComment":
					writeJSON(w, fmt.Sprintf(`{"response":{"items":[{%s"id":202,"owner_id":-9,"post_id":201,"text":%q}]}}`, field, text))
				case "/method/wall.editComment":
					edits++
					text = r.FormValue("message")
					writeJSON(w, `{"response":1}`)
				default:
					t.Fatalf("unexpected method %s", r.URL.Path)
				}
			})
			state, changed, err := client.RepairPublishedText(ctx, 9, 201, 202, "old", "new", "", false, false)
			if err != nil || !changed || state == "" || edits != 0 {
				t.Fatalf("invalid preview: %v", err)
			}
			field = tc.field

			_, applied, err := client.RepairPublishedText(ctx, 9, 201, 202, "old", "new", state, false, true)

			if tc.allowed {
				if err != nil || !applied || edits != 1 || text != "new" || waits != 1 || finishes != 1 {
					t.Fatalf("edit failed: %v edits=%d", err, edits)
				}
			} else if err != ErrHistoricalCommentEditUnavailable || applied || edits != 0 || text != "old" || waits != 0 || finishes != 0 {
				t.Fatalf("unsafe edit: %v edits=%d", err, edits)
			}

			if !tc.allowed {
				text = "new"

				_, changed, err := client.RepairPublishedText(ctx, 9, 201, 202, "old", "new", state, false, false)

				if err != nil || changed || edits != 0 {
					t.Fatalf("проверка применённой правки: ошибка %v, требуется правка %t, запросов записи %d", err, changed, edits)
				}
			}
		})
	}
}
