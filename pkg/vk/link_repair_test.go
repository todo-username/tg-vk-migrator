package vk

import (
	"fmt"
	"net/http"
	"testing"
)

func TestRepairPublishedCommentTextChecksDryRunAndPreservesReply(t *testing.T) {
	const original = "Ответ на элемент №10 альбома публикации: https://t.me/todo_channelname/757?single"
	const updated = "Ответ на элемент №10 альбома публикации: https://vk.ru/wall-236346904_279"
	text := original
	parent, edits := 12, 0
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/wall.getComment":
			writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":280,"post_id":279,"owner_id":-236346904,
				"text":%q,"reply_to_comment":%d,"parents_stack":[12],"attachments":[
				{"type":"photo","photo":{"owner_id":-236346904,"id":5,"access_key":"p"}},
				{"type":"doc","doc":{"owner_id":-236346904,"id":6}}]}]}}`, text, parent))
		case "/method/wall.editComment":
			edits++
			if r.FormValue("owner_id") != "-236346904" || r.FormValue("comment_id") != "280" ||
				r.FormValue("message") != updated || r.FormValue("attachments") != "photo-236346904_5_p,doc-236346904_6" ||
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
		return client.RepairPublishedText(t.Context(), 236346904, 279, 280, expected, updated, state, false, apply)
	}
	if _, _, err := run("different text", "", false); err == nil {
		t.Fatal("dry-run accepted unexpected source text")
	}
	state, changed, err := run(original, "", false)
	if err != nil || state == "" || !changed || edits != 0 {
		t.Fatalf("dry-run: state=%q changed=%t edits=%d error=%v", state, changed, edits, err)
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
	const original = "https://t.me/todo_channelname/757?single"
	const updated = "https://vk.ru/wall-236346904_279"
	text := original
	edits := 0
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/method/wall.getById":
			writeJSON(w, fmt.Sprintf(`{"response":{"items":[{"id":279,"owner_id":-236346904,"text":%q,"attachments":[
				{"type":"photo","photo":{"owner_id":-236346904,"id":5}},
				{"type":"video","video":{"owner_id":-236346904,"id":6,"access_key":"v"}}]}]}}`, text))
		case "/method/wall.edit":
			edits++
			if r.FormValue("owner_id") != "-236346904" || r.FormValue("post_id") != "279" || r.FormValue("message") != updated ||
				r.FormValue("attachments") != "photo-236346904_5,video-236346904_6_v" || r.FormValue("primary_attachments_mode") != "carousel" {
				t.Error("edit did not preserve post identity, attachments or layout")
			}
			text = updated
			writeJSON(w, `{"response":{"post_id":279}}`)
		default:
			t.Errorf("unexpected VK method: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	state, changed, err := client.RepairPublishedText(t.Context(), 236346904, 279, 0, original, updated, "", true, false)
	if err != nil || !changed || edits != 0 {
		t.Fatalf("dry-run: changed=%t edits=%d error=%v", changed, edits, err)
	}
	if _, changed, err := client.RepairPublishedText(t.Context(), 236346904, 279, 0, original, updated, state, true, true); err != nil ||
		!changed || edits != 1 {
		t.Fatalf("apply: changed=%t edits=%d error=%v", changed, edits, err)
	}
}
