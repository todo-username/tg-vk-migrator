package vk

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/SevereCloud/vksdk/v3/api"
)

func TestVerifyCommentWithOmittedPostIDUsesScopedThreadRead(t *testing.T) {
	for _, tc := range []struct {
		name, scoped string
		wantError    bool
	}{
		{"exact ID", `{"response":{"items":[{"id":42}]}}`, false},
		{"different ID", `{"response":{"items":[{"id":43}]}}`, true},
		{"conflicting ID", `{"response":{"items":[{"id":42,"post_id":409}]}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch r.URL.Path {
				case "/method/wall.getComment":
					writeJSON(w, `{"response":{"items":[{"id":42,"parents_stack":[37],"reply_to_comment":39}]}}`)
				case "/method/wall.getComments":
					if r.FormValue("post_id") != "469" || r.FormValue("owner_id") != "-9" ||
						r.FormValue("comment_id") != "37" || r.FormValue("start_comment_id") != "42" {
						t.Errorf("unexpected scoped query: %v", r.Form)
					}
					writeJSON(w, tc.scoped)
				default:
					t.Errorf("unexpected VK call: %s", r.URL.Path)
				}
			})

			err := client.VerifyComment(t.Context(), 9, 469, 42)

			if (err != nil) != tc.wantError || calls.Load() != 2 {
				t.Fatalf("verification = %v, calls = %d", err, calls.Load())
			}
		})
	}
}

func TestCreateCommentParameterErrorRetainsOnlySafeHints(t *testing.T) {
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, `{"error":{"error_code":100,"error_msg":"invalid reply_to_comment: https://fixture.test/?signed=secret", "request_params":[{"key":"access_token","value":"private-token"}]}}`)
	})

	id, err := client.CreateComment(t.Context(), 9, 469, 424, "test", "fixture-guid")

	if id != 0 || !errors.Is(err, api.ErrParam) || !strings.Contains(err.Error(), "VK mentioned reply_to_comment") ||
		strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "private-token") {
		t.Fatalf("id=%d error=%v", id, err)
	}
}

func TestVerifyCommentRequiresEveryAttachmentIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, attachments string
		wantMissing       bool
	}{
		{"complete", `[{"type":"photo","photo":{"owner_id":-9,"id":1}},{"type":"video","video":{"owner_id":-9,"id":2}}]`, false},
		{"wrong owner", `[{"type":"photo","photo":{"owner_id":-9,"id":1}},{"type":"video","video":{"owner_id":-8,"id":2}}]`, true},
		{"wrong type", `[{"type":"photo","photo":{"owner_id":-9,"id":1}},{"type":"doc","doc":{"owner_id":-9,"id":2}}]`, true},
		{"wrong order", `[{"type":"video","video":{"owner_id":-9,"id":2}},{"type":"photo","photo":{"owner_id":-9,"id":1}}]`, true},
		{"extra photo", `[{"type":"photo","photo":{"owner_id":-9,"id":1}},{"type":"video","video":{"owner_id":-9,"id":2}},{"type":"photo","photo":{"owner_id":-9,"id":3}}]`, true},
		{"one missing", `[{"type":"photo","photo":{"owner_id":-9,"id":1}}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/method/wall.getComment" {
					t.Errorf("unexpected method %s", r.URL.Path)
				}
				writeJSON(w, `{"response":{"items":[{"id":42,"post_id":469,"attachments":`+tc.attachments+`}]}}`)
			})
			err := client.VerifyComment(t.Context(), 9, 469, 42, "photo-9_1", "video-9_2_fixture_key")
			if tc.wantMissing && !errors.Is(err, ErrCommentAttachmentsMissing) || !tc.wantMissing && err != nil {
				t.Fatalf("VerifyComment: %v", err)
			}
		})
	}
}

func TestRestoreCommentAttachmentsRejectsExternallyEditedText(t *testing.T) {
	client := newTestClient(t, StaticToken("fixture"), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/method/wall.getComment" {
			t.Errorf("unexpected write to edited comment: %s", r.URL.Path)
		}
		writeJSON(w, `{"response":{"items":[{"id":42,"post_id":469,"text":"Changed by a user"}]}}`)
	})
	err := client.RestoreCommentAttachments(t.Context(), 9, 469, 42,
		"Author\nOriginal text\nhttps://vk.ru/video-9_2", "Author\nOriginal text", "video-9_2")
	if !errors.Is(err, ErrCommentPublicationConflict) {
		t.Fatalf("RestoreCommentAttachments: %v", err)
	}
}
