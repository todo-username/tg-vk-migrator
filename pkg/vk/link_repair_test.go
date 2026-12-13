package vk

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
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
				r.FormValue("message") != updated || r.FormValue("attachments") != "photo-900000001_5_p,doc-900000001_6" ||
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
	_, _, keyErr := run(original, state, true)

	if !errors.Is(keyErr, ErrLinkRepairStateConflict) || !errors.Is(keyErr, ErrLinkRepairConflict) || edits != 0 {
		t.Fatalf("changed access key: edits=%d error=%v", edits, keyErr)
	}
	key = "p"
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
